package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"grey-payout-api/internal/db"
)

// --- infrastructure -------------------------------------------------------

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("DATABASE_URL")
	}
	if dsn == "" {
		dsn = "postgres://grey@localhost:5432/grey_payouts?sslmode=disable"
	}
	conn, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := conn.Ping(); err != nil {
		conn.Close()
		t.Skipf("postgres unavailable (%v); set TEST_DATABASE_URL to run integration tests", err)
	}
	db.MigrateAndSeed(conn)
	t.Cleanup(func() { conn.Close() })
	return conn
}

type fixture struct{ userID, walletID, recipientID string }

func makeFixture(t *testing.T, conn *sql.DB, balance float64) fixture {
	t.Helper()
	f := fixture{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	stmts := []struct {
		q    string
		args []any
	}{
		{"INSERT INTO users (id, email, full_name) VALUES ($1,$2,'Test User')", []any{f.userID, fmt.Sprintf("%s@test.invalid", f.userID)}},
		{"INSERT INTO wallets (id, user_id, currency, balance) VALUES ($1,$2,'USD',$3)", []any{f.walletID, f.userID, balance}},
		{"INSERT INTO recipients (id, user_id, bank_name, account_number, currency) VALUES ($1,$2,'GTBank','0123456789','NGN')", []any{f.recipientID, f.userID}},
	}
	for _, s := range stmts {
		if _, err := conn.Exec(s.q, s.args...); err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = conn.Exec("DELETE FROM transfers WHERE user_id = $1", f.userID)
		_, _ = conn.Exec("DELETE FROM wallets WHERE id = $1", f.walletID)
		_, _ = conn.Exec("DELETE FROM recipients WHERE id = $1", f.recipientID)
		_, _ = conn.Exec("DELETE FROM users WHERE id = $1", f.userID)
	})
	return f
}

func baseInput(f fixture, key string) TransferInput {
	return TransferInput{
		UserID:         f.userID,
		SenderWalletID: f.walletID,
		RecipientID:    f.recipientID,
		QuoteID:        uuid.NewString(), // replaced by makeQuote in each test
		IdempotencyKey: key,
	}
}

// makeQuote inserts a server-priced quote for the fixture (USD->NGN unless
// toCurrency overrides) and returns its ID. Defaults match the old tests:
// amount 50, fee 2, rate 1500, payout 75000.
func makeQuote(t *testing.T, conn *sql.DB, f fixture, amount, fee, rate float64) string {
	t.Helper()
	return makeQuoteTo(t, conn, f, amount, fee, rate, "NGN", time.Hour)
}

func makeQuoteTo(t *testing.T, conn *sql.DB, f fixture, amount, fee, rate float64, toCurrency string, ttl time.Duration) string {
	t.Helper()
	id := uuid.NewString()
	_, err := conn.Exec(`INSERT INTO fx_quotes
		(id, user_id, from_currency, to_currency, rate, amount, fee, payout_amount, expires_at)
		VALUES ($1,$2,'USD',$3,$4,$5,$6,$7, now() + ($8 || ' seconds')::interval)`,
		id, f.userID, toCurrency, rate, amount, fee, amount*rate, int(ttl.Seconds()))
	if err != nil {
		t.Fatalf("makeQuote: %v", err)
	}
	t.Cleanup(func() { _, _ = conn.Exec("DELETE FROM fx_quotes WHERE id = $1", id) })
	return id
}

func withQuote(in TransferInput, quoteID string) TransferInput {
	in.QuoteID = quoteID
	return in
}

func balanceOf(t *testing.T, conn *sql.DB, walletID string) float64 {
	t.Helper()
	var b float64
	if err := conn.QueryRow("SELECT balance FROM wallets WHERE id = $1", walletID).Scan(&b); err != nil {
		t.Fatalf("balance: %v", err)
	}
	return b
}

func transferCount(t *testing.T, conn *sql.DB, userID string) int {
	t.Helper()
	var n int
	if err := conn.QueryRow("SELECT COUNT(*) FROM transfers WHERE user_id = $1", userID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// fakeProvider dedupes by Reference like a real idempotent provider, and
// serves query-by-reference. modes: "success" (default), "definite" (400,
// nothing recorded), "ambiguous" (recorded, then 504 — response lost after
// acceptance), "failed200" (recorded refusal returned as HTTP 200 FAILED),
// "queued" (recorded, HTTP 200 QUEUED).
type fakeProvider struct {
	mu          sync.Mutex
	byRef       map[string]string
	statusByRef map[string]string
	records     []string // references actually recorded (paid)
	httpCalls   int      // POST /v1/payouts calls only
	mode        string
	delay       time.Duration
}

func (f *fakeProvider) handler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		ref := strings.TrimPrefix(r.URL.Path, "/v1/payouts/")
		f.mu.Lock()
		providerRef, ok := f.byRef[ref]
		status := f.statusByRef[ref]
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "payout not found"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"providerRef": providerRef, "status": status})
		return
	}

	var req struct {
		Reference string `json:"reference"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	f.httpCalls++
	if ref, ok := f.byRef[req.Reference]; ok {
		status := f.statusByRef[req.Reference]
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"providerRef": ref, "status": status})
		return
	}
	f.mu.Unlock()

	if f.mode == "definite" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "account closed"})
		return
	}

	status := "COMPLETED"
	switch f.mode {
	case "failed200":
		status = "FAILED"
	case "queued":
		status = "QUEUED"
	}
	f.mu.Lock()
	providerRef := "PRV-" + req.Reference[:min(8, len(req.Reference))]
	f.byRef[req.Reference] = providerRef
	f.statusByRef[req.Reference] = status
	f.records = append(f.records, req.Reference)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if f.mode == "ambiguous" {
		w.WriteHeader(http.StatusGatewayTimeout)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "gateway timeout"})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"providerRef": providerRef, "status": status})
}

func (f *fakeProvider) stats() (httpCalls int, records []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.httpCalls, append([]string(nil), f.records...)
}

func useFakeProvider(t *testing.T, f *fakeProvider) {
	t.Helper()
	if f.byRef == nil {
		f.byRef = map[string]string{}
	}
	if f.statusByRef == nil {
		f.statusByRef = map[string]string{}
	}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	t.Setenv("PAYOUT_PROVIDER_URL", srv.URL)
}

// --- tests ----------------------------------------------------------------

func TestSequentialDuplicateReturnsSameTransfer(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-seq-1"), makeQuote(t, conn, fx, 50, 2, 1500))
	first, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("duplicate returned different transfer: %s vs %s", first.ID, second.ID)
	}
	if got := balanceOf(t, conn, fx.walletID); got != 948 {
		t.Fatalf("balance debited more than once: got %v want 948", got)
	}
	if calls, records := fp.stats(); calls != 1 || len(records) != 1 || records[0] != first.ID {
		t.Fatalf("provider calls=%d records=%v, want 1 call recorded under transfer ID", calls, records)
	}
	if n := transferCount(t, conn, fx.userID); n != 1 {
		t.Fatalf("transfer rows=%d want 1", n)
	}
}

func TestConcurrentDuplicateSameKeyExecutesOnce(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{delay: 200 * time.Millisecond}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-concurrent-1"), makeQuote(t, conn, fx, 50, 2, 1500))
	const n = 10
	results := make([]*Transfer, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = ExecuteTransfer(conn, in)
		}(i)
	}
	close(start)
	wg.Wait()

	id := ""
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d errored: %v", i, errs[i])
		}
		if results[i] == nil {
			t.Fatalf("goroutine %d returned nil transfer", i)
		}
		if id == "" {
			id = results[i].ID
		} else if results[i].ID != id {
			t.Fatalf("goroutine %d got different transfer %s vs %s", i, results[i].ID, id)
		}
	}
	if got := balanceOf(t, conn, fx.walletID); got != 948 {
		t.Fatalf("balance=%v want 948 (exactly one debit)", got)
	}
	if calls, records := fp.stats(); len(records) != 1 || records[0] != id {
		t.Fatalf("provider records=%v calls=%d, want exactly one under %s", records, calls, id)
	}
}

func TestSameKeyDifferentPayloadConflicts(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-conflict-1"), makeQuote(t, conn, fx, 50, 2, 1500))
	if _, err := ExecuteTransfer(conn, in); err != nil {
		t.Fatalf("first: %v", err)
	}
	changed := in
	changed.QuoteID = makeQuote(t, conn, fx, 60, 2, 1500)
	if _, err := ExecuteTransfer(conn, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed payload: err=%v want ErrIdempotencyConflict", err)
	}
	if got := balanceOf(t, conn, fx.walletID); got != 948 {
		t.Fatalf("balance=%v want 948 (conflict must have no side effects)", got)
	}
	if _, records := fp.stats(); len(records) != 1 {
		t.Fatalf("provider records=%v want 1", records)
	}
}

func TestSameKeyDifferentUserIsIndependent(t *testing.T) {
	conn := testDB(t)
	fx1 := makeFixture(t, conn, 1000)
	fx2 := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	r1, err := ExecuteTransfer(conn, withQuote(baseInput(fx1, "shared-key"), makeQuote(t, conn, fx1, 50, 2, 1500)))
	if err != nil {
		t.Fatalf("user1: %v", err)
	}
	r2, err := ExecuteTransfer(conn, withQuote(baseInput(fx2, "shared-key"), makeQuote(t, conn, fx2, 50, 2, 1500)))
	if err != nil {
		t.Fatalf("user2: %v", err)
	}
	if r1.ID == r2.ID {
		t.Fatal("different users must not share a transfer")
	}
	if got := balanceOf(t, conn, fx2.walletID); got != 948 {
		t.Fatalf("user2 balance=%v want 948", got)
	}
}

func TestMissingKeyRejected(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	if _, err := ExecuteTransfer(conn, baseInput(fx, "")); !errors.Is(err, ErrIdempotencyKeyRequired) {
		t.Fatalf("err=%v want ErrIdempotencyKeyRequired", err)
	}
	if got := balanceOf(t, conn, fx.walletID); got != 1000 {
		t.Fatalf("balance=%v want untouched 1000", got)
	}
	if calls, _ := fp.stats(); calls != 0 {
		t.Fatalf("provider called %d times, want 0", calls)
	}
}

func TestFailureBeforeReservationIsRetryableWithSameKey(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 10) // insufficient for 50+2
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-retryable-1"), makeQuote(t, conn, fx, 50, 2, 1500))
	if _, err := ExecuteTransfer(conn, in); !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("first err=%v want insufficient funds", err)
	}
	if n := transferCount(t, conn, fx.userID); n != 0 {
		t.Fatalf("failed validation left %d transfer rows, want 0 (key must not be poisoned)", n)
	}
	if _, err := conn.Exec("UPDATE wallets SET balance = 1000 WHERE id = $1", fx.walletID); err != nil {
		t.Fatal(err)
	}
	got, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("retry after top-up: %v", err)
	}
	if got.Status != "COMPLETED" {
		t.Fatalf("retry status=%q want COMPLETED", got.Status)
	}
}

func TestAmbiguousProviderFailureDoesNotRepayOnRetry(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{mode: "ambiguous"} // records, then 504
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-ambiguous-1"), makeQuote(t, conn, fx, 50, 2, 1500))
	first, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("first call should park PROCESSING, got err %v", err)
	}
	if first.Status != "PROCESSING" {
		t.Fatalf("first status=%q want PROCESSING", first.Status)
	}
	// Transfer is parked PROCESSING, debit stands exactly once.
	var status string
	if err := conn.QueryRow("SELECT status FROM transfers WHERE user_id = $1 AND idempotency_key = $2",
		fx.userID, in.IdempotencyKey).Scan(&status); err != nil {
		t.Fatalf("fetch parked transfer: %v", err)
	}
	if status != "PROCESSING" {
		t.Fatalf("status=%q want PROCESSING", status)
	}
	if got := balanceOf(t, conn, fx.walletID); got != 948 {
		t.Fatalf("balance=%v want 948", got)
	}

	retry, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if retry.Status != "PROCESSING" {
		t.Fatalf("retry status=%q want PROCESSING (parked, not re-dispatched)", retry.Status)
	}
	if calls, records := fp.stats(); calls != 1 || len(records) != 1 {
		t.Fatalf("provider calls=%d records=%v, want exactly 1 of each after retry", calls, records)
	}
	if got := balanceOf(t, conn, fx.walletID); got != 948 {
		t.Fatalf("balance after retry=%v want 948", got)
	}
}

func TestDefiniteProviderFailureRefundsOnce(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{mode: "definite"}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-definite-1"), makeQuote(t, conn, fx, 50, 2, 1500))
	got, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("definite failure should return the FAILED transfer, got err %v", err)
	}
	if got.Status != "FAILED" {
		t.Fatalf("status=%q want FAILED", got.Status)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 1000 {
		t.Fatalf("balance=%v want fully refunded 1000", bal)
	}

	retry, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if retry.ID != got.ID || retry.Status != "FAILED" {
		t.Fatalf("retry returned %+v, want same FAILED transfer", retry)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 1000 {
		t.Fatalf("balance after retry=%v want 1000 (refund exactly once)", bal)
	}
	if calls, records := fp.stats(); calls != 1 || len(records) != 0 {
		t.Fatalf("provider calls=%d records=%v, want 1 call, 0 records", calls, records)
	}
}

func TestCrashAfterReserveResumesOnRetry(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	// Simulate a crash after Tx1 committed (PENDING + debit) but before
	// dispatch: pre-insert the reserved row exactly as ExecuteTransfer
	// would, then call it as a retry.
	in := withQuote(baseInput(fx, "key-crash-1"), makeQuote(t, conn, fx, 50, 2, 1500))
	transferID := uuid.NewString()
	if _, err := conn.Exec(`
		INSERT INTO transfers (id, user_id, wallet_id, recipient_id, amount, fee,
			exchange_rate, payout_amount, status, idempotency_key, request_hash)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'PENDING',$9,$10)`,
		transferID, in.UserID, in.SenderWalletID, in.RecipientID, 50, 2,
		1500, 75000, in.IdempotencyKey, requestHash(in)); err != nil {
		t.Fatalf("seed pending row: %v", err)
	}
	if _, err := conn.Exec("UPDATE wallets SET balance = balance - $1 WHERE id = $2", 52, fx.walletID); err != nil {
		t.Fatal(err)
	}

	got, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got.ID != transferID || got.Status != "COMPLETED" {
		t.Fatalf("resumed transfer = %+v, want original ID %s COMPLETED", got, transferID)
	}
	if _, records := fp.stats(); len(records) != 1 || records[0] != transferID {
		t.Fatalf("provider records=%v, want exactly the original reference", records)
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 948 {
		t.Fatalf("balance=%v want 948 (resume must not re-debit)", bal)
	}
}

func TestReplayReflectsCurrentStoredStatus(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	in := withQuote(baseInput(fx, "key-replay-status-1"), makeQuote(t, conn, fx, 50, 2, 1500))
	first, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	// Simulate a later webhook flipping the stored status.
	if _, err := conn.Exec("UPDATE transfers SET status = 'FAILED' WHERE id = $1", first.ID); err != nil {
		t.Fatal(err)
	}
	replay, err := ExecuteTransfer(conn, in)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if replay.Status != "FAILED" {
		t.Fatalf("replay status=%q want FAILED (DB truth, not cached COMPLETED)", replay.Status)
	}
	if calls, _ := fp.stats(); calls != 1 {
		t.Fatalf("provider calls=%d want 1", calls)
	}
}

func TestDistinctKeysBothExecute(t *testing.T) {
	conn := testDB(t)
	fx := makeFixture(t, conn, 1000)
	fp := &fakeProvider{}
	useFakeProvider(t, fp)

	r1, err := ExecuteTransfer(conn, withQuote(baseInput(fx, "key-a"), makeQuote(t, conn, fx, 50, 2, 1500)))
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	r2, err := ExecuteTransfer(conn, withQuote(baseInput(fx, "key-b"), makeQuote(t, conn, fx, 50, 2, 1500)))
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if r1.ID == r2.ID {
		t.Fatal("distinct keys must produce distinct transfers")
	}
	if bal := balanceOf(t, conn, fx.walletID); bal != 896 {
		t.Fatalf("balance=%v want 896 (two debits)", bal)
	}
	if _, records := fp.stats(); len(records) != 2 {
		t.Fatalf("provider records=%v want 2", records)
	}
}
