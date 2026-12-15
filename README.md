# Grey — Send Money & Local Payouts (PR #42)

## PR Summary
**feat(payouts): Send Money & Local Payouts MVP**

- Implemented multi-currency wallet debiting, FX quote generation, and upstream bank payout integration in Go.
- Added an internal `EventBus` and `QuoteCache` for future scalability.
- Built the React + TypeScript `SendMoneyPage` with live quote preview and recent transfer history.
- **Testing done:** Verified sending `$50 USD` to a seeded NGN bank account locally—wallet balance updated and transfer status shows `COMPLETED`. Ready for production deploy tomorrow.

> For the hardening history, design decisions, and remaining production
> blockers, see [engineering-report.md](engineering-report.md).

## Local Setup

### Prerequisites
- Go 1.22+
- Node.js v20+
- Docker & Docker Compose

### Quick Start
```bash
# 1. Start PostgreSQL and the Mock Payout Provider
docker compose up -d

# 2. Start the Go API server (runs migrations on startup)
cd apps/api
export AUTH_JWT_SECRET=local-dev-only-secret-change-me-0123456789
export AUTH_JWT_ISSUER=local-dev
export AUTH_JWT_AUDIENCE=grey-api
export PAYOUT_WEBHOOK_SECRET=local-dev-webhook-secret
export ALLOW_SEED_DATA=true   # local demo users/wallets only — never in production
go run ./cmd/server

# 3. In a second terminal, start the React + TypeScript frontend
cd apps/web
npm install
npm run dev
```

Notes:

- `/api/*` requires a valid bearer JWT whose `sub` is the user's UUID.
  There is no login screen yet, so API testing requires minting a token
  for a seeded/existing user with the configured secret/JWKS key. Browser
  calls from the UI will return 401 until the login integration registers
  a token provider (see `setAccessTokenProvider` in `apps/web/src/api/client.ts`).
- Demo seeding is opt-in via `ALLOW_SEED_DATA=true`; never enable it outside local development.
- The mock provider's config/payout-list endpoints are test-only and must not be deployed as a real payout provider.
- The frontend API base defaults to `http://localhost:4000/api`; set `VITE_API_BASE` at build/dev time for other environments.

### Tests
```bash
# API (point the integration tests at the Docker Postgres)
cd apps/api
TEST_DATABASE_URL=postgres://grey@localhost:5432/grey_payouts?sslmode=disable go test ./...

# Frontend build check
cd ../web
npm run build
```

### Verification
- Web App: http://localhost:3000
- Go API Health: http://localhost:4000/health
- Mock Payout Provider: http://localhost:4005/health
