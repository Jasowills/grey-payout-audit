package service

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCrossUserWalletRejected(t *testing.T) {
	conn := testDB(t)
	fx1 := makeFixture(t, conn, 1000)
	fx2 := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx1, "key-xuser-wallet"), makeQuote(t, conn, fx1, 50, 2, 1500))
	in.SenderWalletID = fx2.walletID // victim's wallet, attacker's identity
	if _, err := ExecuteTransfer(conn, in); !errors.Is(err, ErrWalletNotFound) {
		t.Fatalf("err=%v want ErrWalletNotFound", err)
	}
	if got := balanceOf(t, conn, fx2.walletID); got != 1000 {
		t.Fatalf("victim balance=%v want untouched 1000", got)
	}
	if calls, _ := fp.stats(); calls != 0 {
		t.Fatalf("provider calls=%d want 0", calls)
	}
}

func TestCrossUserQuoteRejected(t *testing.T) {
	conn := testDB(t)
	fx1 := makeFixture(t, conn, 1000)
	fx2 := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx1, "key-xuser-quote"), makeQuote(t, conn, fx2, 50, 2, 1500))
	if _, err := ExecuteTransfer(conn, in); !errors.Is(err, ErrQuoteNotFound) {
		t.Fatalf("err=%v want ErrQuoteNotFound", err)
	}
	if got := balanceOf(t, conn, fx1.walletID); got != 1000 {
		t.Fatalf("balance=%v want untouched 1000", got)
	}
	if calls, _ := fp.stats(); calls != 0 {
		t.Fatalf("provider calls=%d want 0", calls)
	}
}

func TestExpiredQuoteRejected(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-expired-quote"),
		makeQuoteTo(t, conn, fx, 50, 2, 1500, "NGN", -time.Hour))
	if _, err := ExecuteTransfer(conn, in); !errors.Is(err, ErrQuoteExpired) {
		t.Fatalf("err=%v want ErrQuoteExpired", err)
	}
	if got := balanceOf(t, conn, fx.walletID); got != 1000 {
		t.Fatalf("balance=%v want 1000", got)
	}
	if calls, _ := fp.stats(); calls != 0 {
		t.Fatalf("provider calls=%d want 0", calls)
	}
}

func TestConsumedQuoteRejectedForSecondKey(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	quoteID := makeQuote(t, conn, fx, 50, 2, 1500)
	if _, err := ExecuteTransfer(conn, withQuote(baseInput(fx, "key-consume-1"), quoteID)); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := ExecuteTransfer(conn, withQuote(baseInput(fx, "key-consume-2"), quoteID)); !errors.Is(err, ErrQuoteConsumed) {
		t.Fatalf("second err=%v want ErrQuoteConsumed", err)
	}
	if got := balanceOf(t, conn, fx.walletID); got != 948 {
		t.Fatalf("balance=%v want exactly one debit (948)", got)
	}
	if calls, records := fp.stats(); calls != 1 || len(records) != 1 {
		t.Fatalf("provider calls=%d records=%v want 1/1", calls, records)
	}
}

func TestQuoteCurrencyMismatchRejected(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	// Quote is USD->KES but the fixture recipient is NGN.
	in := withQuote(baseInput(fx, "key-mismatch"),
		makeQuoteTo(t, conn, fx, 50, 2, 1500, "KES", time.Hour))
	if _, err := ExecuteTransfer(conn, in); !errors.Is(err, ErrQuoteMismatch) {
		t.Fatalf("err=%v want ErrQuoteMismatch", err)
	}
	if calls, _ := fp.stats(); calls != 0 {
		t.Fatalf("provider calls=%d want 0", calls)
	}
}

func TestProvider200FailedRefunds(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{mode: "failed200"}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-failed200"), makeQuote(t, conn, fx, 50, 2, 1500))
	got, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if got.Status != "FAILED" {
		t.Fatalf("status=%q want FAILED", got.Status)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 1000 {
		t.Fatalf("balance=%v want refunded 1000", bal)
	}
	retry, err := ExecuteTransfer(conn, in)
	if err != nil || retry.ID != got.ID || retry.Status != "FAILED" {
		t.Fatalf("retry=%+v err=%v want same FAILED transfer", retry, err)
	}
	if calls, _ := fp.stats(); calls != 1 {
		t.Fatalf("provider calls=%d want 1 after retry", calls)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 1000 {
		t.Fatalf("balance after retry=%v want 1000 (refund once)", bal)
	}
}

func TestProviderQueuedThenWebhookFailedRefundsOnce(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{mode: "queued"}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-queued"), makeQuote(t, conn, fx, 50, 2, 1500))
	got, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if got.Status != "QUEUED" {
		t.Fatalf("status=%q want QUEUED", got.Status)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 948 {
		t.Fatalf("balance=%v want 948 while queued", bal)
	}

	failed, err := ApplyPayoutWebhook(conn, got.ID, got.ProviderRef, "FAILED")
	if err != nil {
		t.Fatalf("webhook FAILED: %v", err)
	}
	if failed.Status != "FAILED" {
		t.Fatalf("after webhook status=%q want FAILED", failed.Status)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 1000 {
		t.Fatalf("balance=%v want refunded 1000", bal)
	}
	// Duplicate webhook is a no-op.
	if _, err := ApplyPayoutWebhook(conn, got.ID, got.ProviderRef, "FAILED"); err != nil {
		t.Fatalf("duplicate webhook: %v", err)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 1000 {
		t.Fatalf("balance after duplicate=%v want 1000 (refund once)", bal)
	}
}

func TestWebhookRejectsInvalidTransitionsAndRefs(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{mode: "ambiguous"}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-webhook-transitions"), makeQuote(t, conn, fx, 50, 2, 1500))
	parked, err := ExecuteTransfer(conn, in)
	if err != nil || parked.Status != "PROCESSING" {
		t.Fatalf("setup parked=%+v err=%v want PROCESSING", parked, err)
	}

	// Webhooks may never move a transfer backwards to PENDING.
	if _, err := ApplyPayoutWebhook(conn, parked.ID, "PRV-x", "PENDING"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("PENDING webhook err=%v want ErrInvalidTransition", err)
	}
	// QUEUED with a reference is a legal non-terminal transition.
	queued, err := ApplyPayoutWebhook(conn, parked.ID, "PRV-test123", "QUEUED")
	if err != nil || queued.Status != "QUEUED" {
		t.Fatalf("QUEUED webhook=%+v err=%v", queued, err)
	}
	// Wrong provider reference is rejected without state change.
	if _, err := ApplyPayoutWebhook(conn, parked.ID, "PRV-wrong", "COMPLETED"); !errors.Is(err, ErrProviderRefMismatch) {
		t.Fatalf("wrong ref err=%v want ErrProviderRefMismatch", err)
	}
	// Correct reference completes; a later FAILED cannot regress it or refund.
	done, err := ApplyPayoutWebhook(conn, parked.ID, "PRV-test123", "COMPLETED")
	if err != nil || done.Status != "COMPLETED" {
		t.Fatalf("COMPLETED webhook=%+v err=%v", done, err)
	}
	after, err := ApplyPayoutWebhook(conn, parked.ID, "PRV-test123", "FAILED")
	if err != nil || after.Status != "COMPLETED" {
		t.Fatalf("post-terminal FAILED=%+v err=%v want unchanged COMPLETED", after, err)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 948 {
		t.Fatalf("balance=%v want 948 (no refund after completion)", bal)
	}
}

func expireLease(t *testing.T, conn *sql.DB, id string) {
	t.Helper()
	if _, err := conn.Exec("UPDATE transfers SET dispatch_lease_expires_at = now() - interval '1 second' WHERE id = $1", id); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}

func TestReconcileExpiredProcessingViaProviderQuery(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{mode: "ambiguous"} // paid, response lost
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-reconcile-query"), makeQuote(t, conn, fx, 50, 2, 1500))
	parked, err := ExecuteTransfer(conn, in)
	if err != nil || parked.Status != "PROCESSING" {
		t.Fatalf("setup parked=%+v err=%v", parked, err)
	}
	expireLease(t, conn, parked.ID)

	if _, err := ReconcileStuckTransfers(conn, 20); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	final, err := fetchByID(conn, parked.ID)
	if err != nil {
		t.Fatalf("fetch reconciled: %v", err)
	}
	if final.Status != "COMPLETED" {
		t.Fatalf("status=%q want COMPLETED via provider query", final.Status)
	}
	if calls, records := fp.stats(); calls != 1 || len(records) != 1 {
		t.Fatalf("provider POST calls=%d records=%v want 1/1 (query must not re-dispatch)", calls, records)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 948 {
		t.Fatalf("balance=%v want 948", bal)
	}
}

func TestReplayWithExpiredLeaseReconciles(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{mode: "ambiguous"}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-replay-reconcile"), makeQuote(t, conn, fx, 50, 2, 1500))
	parked, err := ExecuteTransfer(conn, in)
	if err != nil || parked.Status != "PROCESSING" {
		t.Fatalf("setup parked=%+v err=%v", parked, err)
	}
	expireLease(t, conn, parked.ID)

	replay, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if replay.ID != parked.ID || replay.Status != "COMPLETED" {
		t.Fatalf("replay=%+v want original ID COMPLETED", replay)
	}
	if calls, records := fp.stats(); calls != 1 || len(records) != 1 {
		t.Fatalf("provider calls=%d records=%v want 1/1", calls, records)
	}
}

func TestReconcileNotFoundDispatchesOnce(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{} // provider has no record of this reference
	useFakeProvider(t, fp)

	// Simulate crash after claim (PROCESSING, expired lease, debit taken)
	// but before the provider was ever called.
	in := withQuote(baseInput(fx, "key-reconcile-notfound"), makeQuote(t, conn, fx, 50, 2, 1500))
	transferID := uuid.NewString()
	if _, err := conn.Exec(`
		INSERT INTO transfers (id, user_id, wallet_id, recipient_id, amount, fee,
			exchange_rate, payout_amount, status, idempotency_key, request_hash,
			dispatch_owner, dispatch_lease_expires_at)
		VALUES ($1,$2,$3,$4,50,2,1500,75000,'PROCESSING',$5,$6,'old-owner', now() - interval '1 second')`,
		transferID, fx.userID, fx.walletID, fx.recipientID, in.IdempotencyKey, requestHash(in)); err != nil {
		t.Fatalf("seed PROCESSING row: %v", err)
	}
	if _, err := conn.Exec("UPDATE wallets SET balance = balance - 52 WHERE id = $1", fx.walletID); err != nil {
		t.Fatal(err)
	}

	if _, err := ReconcileStuckTransfers(conn, 20); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	final, err := fetchByID(conn, transferID)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if final.Status != "COMPLETED" {
		t.Fatalf("status=%q want COMPLETED after not-found dispatch", final.Status)
	}
	if calls, records := fp.stats(); calls != 1 || len(records) != 1 || records[0] != transferID {
		t.Fatalf("provider calls=%d records=%v want one dispatch under original reference", calls, records)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 948 {
		t.Fatalf("balance=%v want 948 (debit exactly once)", bal)
	}
}
