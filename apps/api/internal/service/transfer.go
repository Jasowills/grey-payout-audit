package service

import (
	"database/sql"
	"errors"
	"sync"

	"github.com/google/uuid"
	"grey-payout-api/internal/events"
	"grey-payout-api/internal/payout"
)

type Transfer struct {
	ID           string  `json:"id"`
	UserID       string  `json:"user_id"`
	WalletID     string  `json:"wallet_id"`
	RecipientID  string  `json:"recipient_id"`
	Amount       float64 `json:"amount"`
	Fee          float64 `json:"fee"`
	ExchangeRate float64 `json:"exchange_rate"`
	PayoutAmount float64 `json:"payout_amount"`
	Status       string  `json:"status"`
	ProviderRef  string  `json:"provider_ref"`
}

type TransferInput struct {
	UserID         string
	SenderWalletID string
	RecipientID    string
	QuoteID        string
	Amount         float64
	Fee            float64
	ExchangeRate   float64
	IdempotencyKey string
}

var (
	idemMu        sync.Mutex
	processedKeys = make(map[string]*Transfer)
)

func ExecuteTransfer(db *sql.DB, in TransferInput) (*Transfer, error) {
	// Return cached result for duplicate requests
	if in.IdempotencyKey != "" {
		idemMu.Lock()
		existing, ok := processedKeys[in.IdempotencyKey]
		idemMu.Unlock()
		if ok {
			return existing, nil
		}
	}

	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var balance float64
	err = tx.QueryRow("SELECT balance FROM wallets WHERE id = $1", in.SenderWalletID).Scan(&balance)
	if err != nil {
		return nil, errors.New("wallet not found")
	}

	totalDebit := in.Amount + in.Fee
	if balance < totalDebit {
		return nil, errors.New("insufficient funds")
	}

	var recCurrency, recAccount string
	err = tx.QueryRow("SELECT currency, account_number FROM recipients WHERE id = $1", in.RecipientID).Scan(&recCurrency, &recAccount)
	if err != nil {
		return nil, errors.New("recipient not found")
	}

	_, err = tx.Exec("UPDATE wallets SET balance = balance - $1 WHERE id = $2", totalDebit, in.SenderWalletID)
	if err != nil {
		return nil, err
	}

	transferID := uuid.NewString()
	payoutAmount := in.Amount * in.ExchangeRate

	payoutRes, err := payout.SendPayout(payout.PayoutRequest{
		Reference:     transferID,
		Amount:        payoutAmount,
		Currency:      recCurrency,
		AccountNumber: recAccount,
	})
	if err != nil {
		return nil, err
	}

	_, err = tx.Exec(`
		INSERT INTO transfers (
			id, user_id, wallet_id, recipient_id, amount, fee, exchange_rate, payout_amount, status, provider_ref
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		transferID, in.UserID, in.SenderWalletID, in.RecipientID,
		in.Amount, in.Fee, in.ExchangeRate, payoutAmount, payoutRes.Status, payoutRes.ProviderRef,
	)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	t := &Transfer{
		ID:           transferID,
		UserID:       in.UserID,
		WalletID:     in.SenderWalletID,
		RecipientID:  in.RecipientID,
		Amount:       in.Amount,
		Fee:          in.Fee,
		ExchangeRate: in.ExchangeRate,
		PayoutAmount: payoutAmount,
		Status:       payoutRes.Status,
		ProviderRef:  payoutRes.ProviderRef,
	}

	if in.IdempotencyKey != "" {
		idemMu.Lock()
		processedKeys[in.IdempotencyKey] = t
		idemMu.Unlock()
	}

	events.GetBus().Publish("transfer.completed", t)
	return t, nil
}
