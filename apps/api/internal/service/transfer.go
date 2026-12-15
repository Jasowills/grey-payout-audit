package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"grey-payout-api/internal/events"
	"grey-payout-api/internal/payout"
)

type Transfer struct {
	ID                     string     `json:"id"`
	UserID                 string     `json:"user_id"`
	WalletID               string     `json:"wallet_id"`
	RecipientID            string     `json:"recipient_id"`
	Amount                 float64    `json:"amount"`
	Fee                    float64    `json:"fee"`
	ExchangeRate           float64    `json:"exchange_rate"`
	PayoutAmount           float64    `json:"payout_amount"`
	Status                 string     `json:"status"`
	ProviderRef            string     `json:"provider_ref"`
	RequestHash            string     `json:"-"`
	ProviderStatus         string     `json:"-"`
	DispatchOwner          string     `json:"-"`
	DispatchLeaseExpiresAt *time.Time `json:"-"`
}

type TransferInput struct {
	UserID         string
	SenderWalletID string
	RecipientID    string
	QuoteID        string
	IdempotencyKey string
}

var (
	ErrIdempotencyKeyRequired = errors.New("idempotency key is required")
	ErrIdempotencyConflict    = errors.New("idempotency key reused with a different payload")
	ErrWalletNotFound         = errors.New("wallet not found")
	ErrRecipientNotFound      = errors.New("recipient not found")
	ErrQuoteNotFound          = errors.New("quote not found")
	ErrQuoteMismatch          = errors.New("quote does not match this transfer")
	ErrQuoteExpired           = errors.New("quote expired")
	ErrQuoteConsumed          = errors.New("quote already consumed")
	ErrInsufficientFunds      = errors.New("insufficient funds")
	ErrInvalidTransition      = errors.New("invalid transfer status transition")
	ErrProviderRefMismatch    = errors.New("provider reference mismatch")
	ErrValidation             = errors.New("validation failed")
)

const (
	dispatchLeaseDuration = 30 * time.Second
	queuedRecheckDelay    = 5 * time.Minute
	pendingGrace          = 30 * time.Second
)

// requestHash fingerprints the economic identity of the request. Amount,
// fee, and rate are deliberately absent: they are resolved server-side
// from the quote, whose ID is bound here.
func requestHash(in TransferInput) string {
	payload := struct {
		UserID         string `json:"userId"`
		SenderWalletID string `json:"senderWalletId"`
		RecipientID    string `json:"recipientId"`
		QuoteID        string `json:"quoteId"`
	}{in.UserID, in.SenderWalletID, in.RecipientID, in.QuoteID}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

const transferColumns = `id, user_id, wallet_id, recipient_id, amount, fee,
	exchange_rate, payout_amount, status, COALESCE(provider_ref, ''),
	COALESCE(request_hash, ''), COALESCE(provider_status, ''),
	COALESCE(dispatch_owner, ''), dispatch_lease_expires_at`

func scanTransfer(row *sql.Row) (*Transfer, error) {
	var t Transfer
	err := row.Scan(&t.ID, &t.UserID, &t.WalletID, &t.RecipientID, &t.Amount,
		&t.Fee, &t.ExchangeRate, &t.PayoutAmount, &t.Status, &t.ProviderRef,
		&t.RequestHash, &t.ProviderStatus, &t.DispatchOwner, &t.DispatchLeaseExpiresAt)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func fetchByIdempotencyKey(q rowQuerier, userID, key string) (*Transfer, error) {
	return scanTransfer(q.QueryRow(
		"SELECT "+transferColumns+" FROM transfers WHERE user_id = $1 AND idempotency_key = $2",
		userID, key))
}

func fetchByID(q rowQuerier, id string) (*Transfer, error) {
	return scanTransfer(q.QueryRow(
		"SELECT "+transferColumns+" FROM transfers WHERE id = $1", id))
}

func leaseExpired(t *Transfer) bool {
	return t.DispatchLeaseExpiresAt == nil || !t.DispatchLeaseExpiresAt.After(time.Now().UTC())
}

func isTerminal(status string) bool {
	return status == "COMPLETED" || status == "FAILED"
}

// existingForReplay verifies the payload fingerprint, then returns the
// stored transfer, resumes a PENDING dispatch, or reconciles an expired
// PROCESSING/QUEUED lease. It never creates a second debit or payout.
func existingForReplay(db *sql.DB, in TransferInput, hash string) (*Transfer, error) {
	existing, err := fetchByIdempotencyKey(db, in.UserID, in.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if existing.RequestHash != hash {
		return nil, ErrIdempotencyConflict
	}
	switch {
	case existing.Status == "PENDING":
		return dispatch(db, existing)
	case (existing.Status == "PROCESSING" || existing.Status == "QUEUED") && leaseExpired(existing):
		return reconcileOne(db, existing.ID)
	default:
		return existing, nil
	}
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// ExecuteTransfer moves money exactly once per (user, idempotency key),
// priced entirely from a server-issued, single-use quote:
//
//  1. Replay lookup wins over revalidation (quote expiry/consumption).
//  2. Reserve tx locks wallet/recipient/quote scoped to the user, inserts
//     the transfer PENDING, debits quote amount+fee, and consumes the
//     quote atomically — then commits BEFORE any provider call.
//  3. Dispatch claims PENDING -> PROCESSING under a lease and calls the
//     provider outside any tx with Reference = transfer ID.
//  4. Provider outcomes are applied through applyProviderOutcome (shared
//     with webhooks and the reconciler). Ambiguous outcomes park the
//     transfer under its lease for reconciliation, never re-dispatch.
func ExecuteTransfer(db *sql.DB, in TransferInput) (*Transfer, error) {
	in.IdempotencyKey = strings.TrimSpace(in.IdempotencyKey)
	if in.IdempotencyKey == "" {
		return nil, ErrIdempotencyKeyRequired
	}
	hash := requestHash(in)

	if _, err := fetchByIdempotencyKey(db, in.UserID, in.IdempotencyKey); err == nil {
		return existingForReplay(db, in, hash)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	transferID := uuid.NewString()

	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var balance float64
	var walletCurrency string
	err = tx.QueryRow("SELECT currency, balance FROM wallets WHERE id = $1 AND user_id = $2 FOR UPDATE",
		in.SenderWalletID, in.UserID).Scan(&walletCurrency, &balance)
	if err != nil {
		return nil, ErrWalletNotFound
	}

	var recCurrency, recAccount string
	err = tx.QueryRow("SELECT currency, account_number FROM recipients WHERE id = $1 AND user_id = $2",
		in.RecipientID, in.UserID).Scan(&recCurrency, &recAccount)
	if err != nil {
		return nil, ErrRecipientNotFound
	}
	_ = recAccount

	var qFrom, qTo string
	var qRate, qAmount, qFee, qPayout sql.NullFloat64
	var qExpires time.Time
	var qConsumed sql.NullTime
	err = tx.QueryRow(`SELECT from_currency, to_currency, rate, amount, fee, payout_amount, expires_at, consumed_at
		FROM fx_quotes WHERE id = $1 AND user_id = $2 FOR UPDATE`, in.QuoteID, in.UserID).
		Scan(&qFrom, &qTo, &qRate, &qAmount, &qFee, &qPayout, &qExpires, &qConsumed)
	if err != nil {
		return nil, ErrQuoteNotFound
	}
	if !qAmount.Valid || !qFee.Valid || !qPayout.Valid || !qRate.Valid ||
		!finite(qAmount.Float64) || !finite(qFee.Float64) || !finite(qRate.Float64) || !finite(qPayout.Float64) ||
		qAmount.Float64 <= 0 || qFee.Float64 < 0 || qRate.Float64 <= 0 || qPayout.Float64 < 0 {
		return nil, ErrQuoteMismatch
	}
	if qFrom != walletCurrency || qTo != recCurrency {
		return nil, ErrQuoteMismatch
	}
	amount, fee, rate, payoutAmount := qAmount.Float64, qFee.Float64, qRate.Float64, qPayout.Float64

	// Insert before consumed/expiry checks so a same-key concurrent loser
	// rolls back and replays the winner instead of seeing a spurious
	// consumed-quoted error.
	res, err := tx.Exec(`
		INSERT INTO transfers (
			id, user_id, wallet_id, recipient_id, amount, fee, exchange_rate,
			payout_amount, status, provider_ref, idempotency_key, request_hash
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		ON CONFLICT (user_id, idempotency_key) DO NOTHING`,
		transferID, in.UserID, in.SenderWalletID, in.RecipientID,
		amount, fee, rate, payoutAmount, "PENDING", nil, in.IdempotencyKey, hash)
	if err != nil {
		return nil, err
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if inserted == 0 {
		_ = tx.Rollback()
		return existingForReplay(db, in, hash)
	}

	if qConsumed.Valid {
		return nil, ErrQuoteConsumed
	}
	if !qExpires.After(time.Now().UTC()) {
		return nil, ErrQuoteExpired
	}

	totalDebit := amount + fee
	if balance < totalDebit {
		return nil, ErrInsufficientFunds
	}
	if _, err := tx.Exec("UPDATE wallets SET balance = balance - $1 WHERE id = $2", totalDebit, in.SenderWalletID); err != nil {
		return nil, err
	}
	ures, err := tx.Exec("UPDATE fx_quotes SET consumed_at = now() WHERE id = $1 AND consumed_at IS NULL", in.QuoteID)
	if err != nil {
		return nil, err
	}
	if n, _ := ures.RowsAffected(); n != 1 {
		return nil, ErrQuoteConsumed
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	t := &Transfer{
		ID:           transferID,
		UserID:       in.UserID,
		WalletID:     in.SenderWalletID,
		RecipientID:  in.RecipientID,
		Amount:       amount,
		Fee:          fee,
		ExchangeRate: rate,
		PayoutAmount: payoutAmount,
		Status:       "PENDING",
	}
	return dispatch(db, t)
}

// dispatch fetches the recipient before claiming, claims PENDING under a
// fresh lease, and calls the provider. Claim losers return the stored row.
func dispatch(db *sql.DB, t *Transfer) (*Transfer, error) {
	var recCurrency, recAccount string
	if err := db.QueryRow("SELECT currency, account_number FROM recipients WHERE id = $1 AND user_id = $2",
		t.RecipientID, t.UserID).Scan(&recCurrency, &recAccount); err != nil {
		// Still PENDING and safely retryable; nothing was claimed.
		return nil, ErrRecipientNotFound
	}

	owner := uuid.NewString()
	res, err := db.Exec(`UPDATE transfers
		SET status = 'PROCESSING', dispatch_owner = $2,
		    dispatch_lease_expires_at = now() + ($3 || ' seconds')::interval
		WHERE id = $1 AND status = 'PENDING'`, t.ID, owner, int(dispatchLeaseDuration.Seconds()))
	if err != nil {
		return nil, err
	}
	claimed, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if claimed == 0 {
		return fetchByID(db, t.ID)
	}
	return callProviderAndApply(db, t, owner, recCurrency, recAccount)
}

// callProviderAndApply performs the provider call for an already-claimed
// PROCESSING transfer and applies the outcome. Ambiguous failures release
// the lease and return the parked transfer without a further dispatch.
func callProviderAndApply(db *sql.DB, t *Transfer, owner, recCurrency, recAccount string) (*Transfer, error) {
	payoutRes, err := payout.SendPayoutContext(context.Background(), payout.PayoutRequest{
		Reference:     t.ID,
		Amount:        t.PayoutAmount,
		Currency:      recCurrency,
		AccountNumber: recAccount,
	})
	if err != nil {
		if payout.IsDefinite(err) {
			return applyOutcome(db, t.ID, "FAILED", "", owner)
		}
		_ = releaseLease(db, t.ID, owner, dispatchLeaseDuration)
		return fetchByID(db, t.ID)
	}
	return applyOutcome(db, t.ID, payoutRes.Status, payoutRes.ProviderRef, owner)
}

func releaseLease(db *sql.DB, id, owner string, delay time.Duration) error {
	_, err := db.Exec(`UPDATE transfers
		SET dispatch_owner = NULL,
		    dispatch_lease_expires_at = now() + ($3 || ' seconds')::interval
		WHERE id = $1 AND dispatch_owner = $2 AND status = 'PROCESSING'`,
		id, owner, int(delay.Seconds()))
	return err
}

func normalizeStatus(raw string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "COMPLETED":
		return "COMPLETED", true
	case "FAILED", "REJECTED":
		return "FAILED", true
	case "QUEUED", "PENDING":
		return "QUEUED", true
	default:
		return "", false
	}
}

// applyProviderOutcome is the single transition point shared by dispatch,
// webhooks, and reconciliation. It locks the transfer row, fences stale
// dispatch owners, treats terminal rows as no-ops, refunds exactly once on
// FAILED, and parks unknown statuses for reconciliation.
func applyOutcome(db *sql.DB, id, rawStatus, providerRef, expectedOwner string) (*Transfer, error) {
	normalized, known := normalizeStatus(rawStatus)

	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var row Transfer
	err = tx.QueryRow("SELECT "+transferColumns+" FROM transfers WHERE id = $1 FOR UPDATE", id).
		Scan(&row.ID, &row.UserID, &row.WalletID, &row.RecipientID, &row.Amount, &row.Fee,
			&row.ExchangeRate, &row.PayoutAmount, &row.Status, &row.ProviderRef, &row.RequestHash,
			&row.ProviderStatus, &row.DispatchOwner, &row.DispatchLeaseExpiresAt)
	if err != nil {
		return nil, err
	}

	if isTerminal(row.Status) {
		return &row, nil
	}
	if providerRef != "" && row.ProviderRef != "" && providerRef != row.ProviderRef {
		return nil, ErrProviderRefMismatch
	}
	if expectedOwner != "" && row.DispatchOwner != expectedOwner {
		return &row, nil // stale dispatcher lost its lease; fencing no-op
	}
	if row.Status != "PROCESSING" && row.Status != "QUEUED" {
		return nil, ErrInvalidTransition
	}

	if !known {
		// Park with the raw status preserved for ops; lease release lets a
		// later reconciliation re-query the provider.
		if _, err := tx.Exec(`UPDATE transfers SET provider_status = $1, dispatch_owner = NULL,
			dispatch_lease_expires_at = now() + ($2 || ' seconds')::interval WHERE id = $3`,
			rawStatus, int(dispatchLeaseDuration.Seconds()), id); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		row.ProviderStatus = rawStatus
		return &row, nil
	}

	mergedRef := row.ProviderRef
	if providerRef != "" {
		mergedRef = providerRef
	}

	switch normalized {
	case "QUEUED":
		if _, err := tx.Exec(`UPDATE transfers SET status = 'QUEUED', provider_ref = $1,
			provider_status = $2, dispatch_owner = NULL,
			dispatch_lease_expires_at = now() + ($3 || ' seconds')::interval WHERE id = $4`,
			mergedRef, rawStatus, int(queuedRecheckDelay.Seconds()), id); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		row.Status = "QUEUED"
		row.ProviderRef = mergedRef
		row.ProviderStatus = rawStatus
		return &row, nil

	case "COMPLETED":
		if _, err := tx.Exec(`UPDATE transfers SET status = 'COMPLETED', provider_ref = $1,
			provider_status = $2, dispatch_owner = NULL, dispatch_lease_expires_at = NULL
			WHERE id = $3`, mergedRef, rawStatus, id); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		row.Status = "COMPLETED"
		row.ProviderRef = mergedRef
		row.ProviderStatus = rawStatus
		events.GetBus().Publish("transfer.completed", &row)
		return &row, nil

	default: // FAILED — refund in the same tx; row lock + terminal guard make it exactly once
		wres, err := tx.Exec("UPDATE wallets SET balance = balance + $1 WHERE id = $2",
			row.Amount+row.Fee, row.WalletID)
		if err != nil {
			return nil, err
		}
		if n, _ := wres.RowsAffected(); n != 1 {
			return nil, ErrWalletNotFound
		}
		if _, err := tx.Exec(`UPDATE transfers SET status = 'FAILED', provider_ref = $1,
			provider_status = $2, dispatch_owner = NULL, dispatch_lease_expires_at = NULL
			WHERE id = $3`, mergedRef, rawStatus, id); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		row.Status = "FAILED"
		row.ProviderRef = mergedRef
		row.ProviderStatus = rawStatus
		return &row, nil
	}
}

// ApplyPayoutWebhook applies a signature-verified provider webhook. The
// caller (HTTP handler) is responsible for signature verification; this
// function enforces status/reference/transition validity.
func ApplyPayoutWebhook(db *sql.DB, transferID, providerRef, rawStatus string) (*Transfer, error) {
	// PENDING is a valid provider *response* synonym for QUEUED in
	// dispatch, but a webhook may never regress a transfer to it.
	if strings.EqualFold(strings.TrimSpace(rawStatus), "PENDING") {
		return nil, ErrInvalidTransition
	}
	normalized, known := normalizeStatus(rawStatus)
	if !known {
		return nil, ErrInvalidTransition
	}
	if normalized == "COMPLETED" || normalized == "FAILED" {
		if strings.TrimSpace(providerRef) == "" {
			return nil, ErrValidation
		}
	}
	return applyOutcome(db, transferID, rawStatus, providerRef, "")
}

// reconcileOne recovers one stuck transfer: PENDING is dispatched, an
// expired PROCESSING/QUEUED lease is claimed and resolved by querying the
// provider by reference (dispatching once only on authoritative not-found).
func reconcileOne(db *sql.DB, id string) (*Transfer, error) {
	t, err := fetchByID(db, id)
	if err != nil {
		return nil, err
	}
	switch {
	case isTerminal(t.Status):
		return t, nil
	case t.Status == "PENDING":
		return dispatch(db, t)
	case t.Status == "PROCESSING" || t.Status == "QUEUED":
		if !leaseExpired(t) {
			return t, nil
		}
	default:
		return t, nil
	}

	owner := uuid.NewString()
	res, err := db.Exec(`UPDATE transfers
		SET status = 'PROCESSING', dispatch_owner = $2,
		    dispatch_lease_expires_at = now() + ($3 || ' seconds')::interval
		WHERE id = $1 AND status IN ('PROCESSING', 'QUEUED')
		  AND (dispatch_lease_expires_at IS NULL OR dispatch_lease_expires_at <= now())`,
		id, owner, int(dispatchLeaseDuration.Seconds()))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fetchByID(db, id)
	}
	t.DispatchOwner = owner

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := payout.GetPayoutByReference(ctx, id)
	if err != nil {
		if errors.Is(err, payout.ErrNotFound) {
			// Provider has no record: it never accepted this reference, so
			// dispatching once under the same reference is safe.
			var recCurrency, recAccount string
			if ferr := db.QueryRow("SELECT currency, account_number FROM recipients WHERE id = $1 AND user_id = $2",
				t.RecipientID, t.UserID).Scan(&recCurrency, &recAccount); ferr != nil {
				_, _ = db.Exec(`UPDATE transfers SET status = 'PENDING', dispatch_owner = NULL,
					dispatch_lease_expires_at = NULL WHERE id = $1 AND dispatch_owner = $2`, id, owner)
				return fetchByID(db, id)
			}
			return callProviderAndApply(db, t, owner, recCurrency, recAccount)
		}
		_ = releaseLease(db, id, owner, dispatchLeaseDuration)
		return fetchByID(db, id)
	}
	return applyOutcome(db, id, resp.Status, resp.ProviderRef, owner)
}

// ReconcileStuckTransfers claims and resolves up to limit stuck transfers.
// It is safe to run concurrently from multiple processes: leasing and
// conditional transitions admit exactly one resolver per transfer.
func ReconcileStuckTransfers(db *sql.DB, limit int) (int, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := db.Query(`
		SELECT id FROM transfers
		WHERE (status = 'PENDING' AND created_at < now() - ($1 || ' seconds')::interval)
		   OR (status IN ('PROCESSING', 'QUEUED')
		       AND (dispatch_lease_expires_at IS NULL OR dispatch_lease_expires_at <= now()))
		ORDER BY COALESCE(dispatch_lease_expires_at, created_at)
		LIMIT $2`, int(pendingGrace.Seconds()), limit)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	processed := 0
	var lastErr error
	for _, id := range ids {
		if _, err := reconcileOne(db, id); err != nil {
			lastErr = err
			continue
		}
		processed++
	}
	return processed, lastErr
}
