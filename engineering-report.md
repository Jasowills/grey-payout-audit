# Engineering report: hardening the Grey payout flow

**Status:** substantially hardened for staging, **not ready for production with real funds**.  
**Stack:** Go API, React/TypeScript, PostgreSQL, mock payout provider.

## TL;DR

We started from an MVP that could happily send $50 in a local demo and mostly stopped there.

Tracing the full path — frontend → quote → transfer service → wallet debit → payout provider → webhook — showed that the happy path concealed a few serious problems:

- idempotency lived in process memory and was never actually sent by the frontend;
- the provider was called inside the DB transaction, so an ambiguous provider failure could mean “recipient paid, wallet debited nowhere, no transfer record”;
- identity came from a spoofable header;
- clients supplied the amount, fee, and exchange rate;
- an expired quote could be reused forever;
- the payout webhook accepted arbitrary statuses from anyone;
- a provider response of “200 but FAILED” was treated as success.

Over several passes we rebuilt the transfer path around a persisted reservation, retried it under concurrency and restart simulations, then did independent reviews that found the next layer of problems. Those reviews drove the second round of work: real authentication/ownership checks, server-priced single-use quotes, verified and transition-guarded webhooks, and lease-based recovery for transfers interrupted mid-dispatch.

Tests are green locally, including integration tests against Postgres and a fake provider. Almost everything that still blocks production is now an external integration or operational concern rather than a missing guardrail in the transfer handler: a real IdP/login flow, the real payout provider's contract, live FX pricing, decimal money, and deployment/observability hardening.

---

## What the app was when we picked it up

The existing PR description said, in effect, “sent $50 to a seeded NGN account, balance updated, status COMPLETED, ready to deploy tomorrow.”

That statement was true for the narrow path it exercised. It was not evidence that the system was safe to ship:

- one user;
- one attempt;
- provider healthy and answering synchronously;
- no restart, retry, timeout, double-click, or forged request;
- fees and rates supplied by the browser;
- identity supplied by a header the browser never even set.

Our first job was therefore not to add features. It was to trace where money could be duplicated, lost, mispriced, or moved by someone else.

Main flow before the work:

```text
SendMoneyPage
  -> POST /api/quotes
  -> POST /api/transfers
     -> service.ExecuteTransfer
        -> SELECT balance / wallet UPDATE (inside tx)
        -> payout.SendPayout (inside same tx)
        -> INSERT transfers
        -> COMMIT
        -> remember idempotency key in a Go map
  -> provider webhook blindly UPDATEs transfers.status
```

That ordering is the root of several problems below.

---

## Round 1: idempotency

### What was broken

Idempotency looked implemented at a glance. The CORS allowlist mentioned `Idempotency-Key`, the handler forwarded it, and the service had a mutex-protected map. Every layer underneath was ineffective:

1. **The frontend never sent the header.** `apiFetch` only set `Content-Type`, and the send button was never disabled.
2. **Empty keys silently bypassed protection.** The common path from the real UI had no key at all.
3. **Check-then-act race.** The service checked the map, unlocked it, executed the whole transfer, and only then stored the key. Ten concurrent duplicates could all miss the cache and all execute.
4. **Process-local state.** A restart or second API replica forgot every key. There was no DB column or unique constraint to fall back on.
5. **Provider reference changed per attempt.** A fresh transfer UUID was generated on each execution and sent as the provider reference, so even a provider that supported dedupe could not recognize retries.
6. **Post-commit storage.** If the process died after provider success but before the map store, a retry executed again.
7. **Unscoped keys.** The map key was not scoped by user or payload. Another user reusing a key could receive the first user's transfer; same key/different amount silently returned the first result.

The only scenario that worked was a sequential duplicate, in the same process, after a fully successful commit, from a client that actually sent a key. The shipped frontend never did.

### What we changed

We replaced the map with the database as the arbiter:

- The frontend generates one UUID per send attempt, retains it on network errors, clears it only when the attempt reaches a known terminal outcome, and disables the button while sending.
- `POST /api/transfers` requires an `Idempotency-Key`.
- `transfers` gained `idempotency_key` and `request_hash`, plus `UNIQUE(user_id, idempotency_key)`.
- A short reserve transaction now:
  - locks/checks the wallet;
  - inserts the transfer as `PENDING` with a pre-generated ID;
  - debits the wallet;
  - commits **before** calling the provider.
- Concurrent duplicates either replay the committed row or lose the unique-index race, roll back cleanly, and replay the winner.
- The provider receives `Reference = transferID`, stable for the life of the transfer.
- If the process crashes after reserve but before dispatch, a retry resumes dispatch under the same ID/reference.
- Same key with a different payload is now a 409 conflict, not a silent replay.

This deliberately traded the old illusion of all-or-nothing atomicity for a visible state machine. You cannot atomically commit a Postgres transaction and move money at an external bank in one step; pretending otherwise was how paid-but-unrecorded transfers happened before.

---

## Round 2: the review that changed the scope

After idempotency, we reviewed the new design as if we were trying to break it. Four critical issues remained.

### 1. Authentication and ownership

`getUserID` trusted `X-User-Id` and defaulted to a seeded user. Any origin could call the API as any user, and the service fetched wallets/recipients by ID alone. With a fresh generated idempotency key, an attacker could drain a victim's wallet.

#### Implemented

- Added `internal/auth`:
  - bearer JWT verification with pinned algorithms;
  - JWKS/RS256 preferred, HS256 supported for single-issuer deployments;
  - expiration required; issuer/audience checked when configured;
  - subject must be a UUID.
- All `/api/*` routes now sit behind middleware.
- The user ID comes only from verified token context.
- CORS is no longer `*`; it echoes only the configured frontend origin.
- Wallet, recipient, and quote queries are scoped with `AND user_id = actor`.
- Transfer-history recipient lookups are user-scoped too.
- Demo seeding is split from migration and runs only with `ALLOW_SEED_DATA=true`.

#### Tradeoff / remaining problem

There is still no login flow in this repo. The frontend has a token-provider hook (`setAccessTokenProvider`) but nothing registers one yet, and the app has no session/token acquisition code. So the backend is fail-closed and testable, but a real user still cannot sign in through this UI. That integration is a launch gate, not something we wanted to fake with passwords or `localStorage` tokens.

### 2. Client-controlled pricing and reusable quotes

Clients supplied amount, fee, and exchange rate. The resulting debit and payout were computed directly from their JSON. A fabricated/expired quote was accepted because the service never read `fx_quotes`. Worse, a negative amount would credit the wallet: the debit is `balance - (amount + fee)`, and both terms could be negative.

#### Implemented

- Quote creation now:
  - requires the authenticated user;
  - rejects non-positive/non-finite amounts;
  - rejects unsupported currency pairs instead of defaulting to `1500`;
  - stores user, amount, fee, rate, and payout on the quote row.
- Transfer requests now contain only wallet ID, recipient ID, and quote ID. Any pricing fields a client sends are ignored.
- Reserve now locks the quote `FOR UPDATE`, verifies:
  - quote belongs to the actor;
  - wallet currency matches quote source;
  - recipient currency matches quote destination;
  - amount/fee/rate/payout are finite and valid;
  - quote has not expired;
  - quote has not been consumed.
- The quote is consumed in the same reserve transaction as the debit.
- Insufficient funds rolls back, so the quote remains unconsumed and the same key/quote can be retried within its TTL.
- Replay lookup happens before quote revalidation, so retries work after the quote has been consumed or expired.

#### Tradeoff / remaining problem

Rates still come from three seeded entries in an in-memory cache whose timestamps are ignored. We made unknown pairs fail closed and made quotes single-use/short-lived, but we did not invent a live FX provider. A long-lived process can still honor an economically stale seeded rate. Money also remains `float64`/`DOUBLE PRECISION`; server-side terms stop tampering and negative minting, but decimal money and a ledger are still future work.

### 3. Unauthenticated webhook

The webhook blindly applied any status:

```sql
UPDATE transfers SET status = $1, provider_ref = ... WHERE id = $3
```

Anyone who learned a transfer ID could mark it `COMPLETED` without payment, freeze it in `PROCESSING`, reset it to `PENDING`, or mark it `FAILED` without a refund. In the new state machine this was especially dangerous because `status` drives dispatch claims and replay behavior.

#### Implemented

- The handler reads the raw body (bounded to 64 KiB) and verifies an HMAC-SHA256 signature over `timestamp + "." + body` before decoding. Timestamps are limited to a five-minute window.
- No webhook secret configured → 503, fail closed.
- `ApplyPayoutWebhook` rejects raw `PENDING` and unknown statuses and requires a provider reference for terminal webhooks.
- Webhooks, synchronous dispatch, and reconciliation now share one `applyProviderOutcome` transition function:
  - only `PROCESSING/QUEUED` may transition;
  - terminal duplicates/conflicts are no-ops;
  - provider-reference mismatches are rejected;
  - `FAILED` refunds in the same transaction;
  - `COMPLETED` publishes the completion event once.

#### Tradeoff / remaining problem

The HMAC scheme and header names are the contract this codebase now codes against; they are not verified against a real provider. If the provider uses different headers, a different signed payload, or asymmetric signatures, only `internal/payout/webhook.go` and its fixtures should need to change — but that verification has not happened yet. There is also no persisted webhook-event ID dedupe table; we rely on timestamp checks plus idempotent conditional transitions.

### 4. Provider dispatch had no safe recovery

Even with reserve-first idempotency, a crash after claiming `PROCESSING` but before calling/finalizing the provider could park debited funds forever. A provider response of HTTP 200 with `FAILED` was stored as failure without refunding. Slow/ambiguous responses had no path back.

#### Implemented

- Dispatch fetches the recipient **before** claiming, so a missing recipient leaves the transfer safely `PENDING`.
- Claims carry a per-attempt owner UUID and a 30-second lease.
- Provider calls happen outside DB transactions, with a bounded client timeout and context-aware request construction.
- Provider outcomes are normalized explicitly:
  - `COMPLETED` → terminal success;
  - `FAILED/REJECTED` or a definite HTTP rejection → terminal failure and refund;
  - `QUEUED` (and provider-response `PENDING`) → non-terminal, rechecked after five minutes;
  - unknown → raw status stored in `provider_status`, remains non-terminal for reconciliation.
- Ambiguous failures release the lease and return the parked transfer (HTTP 202) instead of pretending success or refunding blindly.
- A reconciler goroutine runs every 15 seconds in the existing API process:
  - claims aged `PENDING` rows;
  - reclaims expired `PROCESSING/QUEUED` leases;
  - queries the provider by transfer reference;
  - applies found outcomes;
  - dispatches once only on authoritative not-found;
  - releases the lease and retries later on ambiguous query failures.
- Client replay with an expired lease invokes the same reconciliation path.
- Graceful shutdown was added.

#### Tradeoff / remaining problem

The reconciler assumes the provider can be queried by reference and that a 404 means “never accepted” (after the lease/grace semantics). It also assumes dispatch-by-reference is safe/idempotent where used. Those are reasonable designs, but they are **not verified against a real provider**. Unknown statuses can also loop through reconciliation indefinitely; there is no max-age escalation or alert yet.

---

## Frontend changes worth calling out

The frontend changes were small but consequential:

- `apiFetch` can inject a bearer token once the host app registers a provider.
- The API base can be configured with `VITE_API_BASE`.
- Transfers now send only wallet/recipient/quote IDs; pricing is server-resolved.
- The idempotency fingerprint is wallet + recipient + quote ID. Removing the raw amount string avoids treating `50` and `50.0` as different attempts.
- The UI distinguishes terminal success, terminal refunded failure, and processing. Processing retains the attempt key.
- Post-send data refresh was separated from the send result. Previously, because the attempt was cleared before `loadData()` inside the same `try`, a failed refresh after a successful payment could display an error and invite a second payment under a new key.

Still missing on the frontend: actual login/token registration, persisting an unresolved attempt across refresh/tabs, clearing a stale displayed quote when amount/recipient changes, and automated component tests.

---

## Tests and verification

We used the existing mock/provider seams rather than adding a production abstraction layer just for tests. The payout client reads `PAYOUT_PROVIDER_URL` per call, so integration tests can point it at an `httptest` fake provider that dedupes by reference and can simulate definite rejection, record-then-504 ambiguity, queued responses, HTTP-200 failures, and query-by-reference.

Current automated coverage includes:

- **Idempotency:** sequential duplicates, 10-goroutine concurrent duplicates, payload conflicts, missing keys, cross-user key independence, retryable pre-reservation failures, crash-after-reserve resume, distinct keys.
- **Quotes/ownership:** cross-user wallet/quote rejection, expired quotes, consumed quotes, currency mismatches, insufficient-funds non-consumption.
- **Provider outcomes:** definite refusal refunds once, HTTP-200 `FAILED` refunds, `QUEUED` remains non-terminal, ambiguous record-then-504 does not re-pay on retry.
- **Webhooks:** signature valid/tampered/stale cases, invalid transitions, provider-ref mismatch, terminal no-ops, queued→failed refund-once.
- **Recovery:** expired-lease reconciliation via provider query, replay-triggered reconciliation, not-found dispatch under the original reference.
- **Auth:** HS256 valid/expired/wrong-secret/no-exp/bad-subject cases, middleware context, RS256 via a generated JWKS.

Verification run:

```text
go test ./... -count=1     # all packages pass against Postgres
go vet ./...               # clean (api and mock provider)
npm run build             # passes
go test -race (selected)   # concurrent/reconcile paths pass
```

Two honest false starts were caught by tests/E2E:

1. The first webhook implementation normalized a raw `PENDING` webhook to `QUEUED`; a failing test forced an explicit rejection in `ApplyPayoutWebhook`.
2. The first HTTP smoke test after the idempotency rewrite accidentally talked to a stale pre-fix server still bound to port 4000. Its results looked plausible until we noticed the new binary had failed to bind. We killed the stale process, reran against the new binary, and verified 401/400/404/409 behavior directly.

The final E2E smoke verified, among other things:

- no/bad token → 401;
- unsupported quote pair → 400;
- tampered transfer pricing fields ignored;
- duplicate key → same transfer, exactly one quoted debit;
- cross-user wallet use → 404;
- unsigned/wrong-secret webhook → 401;
- signed `PENDING` webhook → 409;
- signed post-completion `FAILED` → state unchanged;
- provider query by reference → completed record.

---

## What is still pending

### Before real money

1. **Identity integration.** Choose/deploy the IdP, decide how `sub` maps to `users.id`, wire login/token refresh into the frontend, require issuer/audience in production, and enforce minimum secret strength if HS256 is used anywhere.
2. **Real payout-provider contract.** Confirm and fixture-test:
   - webhook signature scheme, headers, timestamp format, secret rotation;
   - status vocabulary;
   - dispatch dedupe by `Reference`;
   - query-by-reference endpoint and the exact meaning/timing of 404;
   - provider authentication and TLS requirements.
3. **Live FX.** Replace seeded static cache rates with a fresh source, cache TTL/refresh, spread/precision policy, and alerts. Unknown pairs should continue to fail closed.
4. **Decimal money and auditability.** Move balances/amounts to decimal or minor units, add DB constraints, and add a ledger/outbox so every debit, refund, fee, and provider settlement can be reconciled.
5. **Deployment.** Replace startup migrations with versioned migrations (especially concurrent index creation), drain old clients/instances during the breaking auth/quote rollout, and provide production Docker/TLS/secret configuration. Remove the mock provider and trust-auth local Postgres from any production-like deployment.
6. **Operations.** Deep health checks, structured logs with request/transfer correlation, metrics/alerts for aged `PROCESSING/QUEUED`, unknown provider statuses, webhook conflicts, and reconciliation failures.

### Hardening still to do

- Rate limits and body-size limits on quote/transfer endpoints; `fx_quotes` retention/cleanup.
- HTTP server read/write/header timeouts and DB statement/lock timeouts.
- Generic client errors on the remaining GET handlers (some still return raw DB errors).
- Pagination/indexes for transfer history and a join instead of the current N+1 recipient lookup.
- Frontend automated tests and persisted unresolved-attempt handling across refresh/tabs.
- Handler-level tests for `cmd/server` routing/CORS/quote/webhook wiring (currently covered by middleware/service unit tests plus manual E2E).
- A durable event/outbox path if downstream subscribers ever replace the current log-only in-memory event bus.

---

## How to run locally

Prerequisites: Go, Node 20+, Docker.

```bash
docker compose up -d          # Postgres + mock payout provider
cd apps/api
# Configure AUTH_JWT_SECRET (or AUTH_JWKS_URL), PAYOUT_WEBHOOK_SECRET,
# and set ALLOW_SEED_DATA=true only for the seeded local demo users.
go run ./cmd/server

cd apps/web
npm install
npm run dev
```

Notes for local runs:

- The backend now rejects `/api/*` calls without a valid bearer token; there is no login screen yet, so API testing requires a JWT minted for a seeded/existing user UUID with your configured issuer/audience/secret or JWKS key.
- The frontend still needs a registered token provider from the future login integration before browser calls will succeed.
- The mock provider exposes test-only config/payout-list endpoints and must not be deployed as the real provider.

## Bottom line

The transfer core is in a much better place: duplicate requests are arbitrated by Postgres, pricing is server-owned and single-use, ownership is checked, webhooks are authenticated and transition-guarded, and interrupted dispatches have a recovery path instead of disappearing.

We would still not put customer funds through it today. The remaining work is mostly making the outside world real — identity, bank/provider contract, live FX, decimal ledger accounting, and production operations — rather than fixing another obvious hole in the handler. That distinction is progress, but it is not a launch approval.
