package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
	"grey-payout-api/internal/cache"
	"grey-payout-api/internal/db"
	"grey-payout-api/internal/service"
)

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-User-Id, Idempotency-Key")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func getUserID(r *http.Request) string {
	if id := r.Header.Get("X-User-Id"); id != "" {
		return id
	}
	return "11111111-1111-1111-1111-111111111111"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	conn := db.Connect()
	defer conn.Close()
	db.MigrateAndSeed(conn)

	quoteCache := cache.NewQuoteCache()
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("GET /api/wallets", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query("SELECT id, user_id, currency, balance FROM wallets WHERE user_id = $1", getUserID(r))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()

		type Wallet struct {
			ID       string  `json:"id"`
			UserID   string  `json:"user_id"`
			Currency string  `json:"currency"`
			Balance  float64 `json:"balance"`
		}
		wallets := []Wallet{}
		for rows.Next() {
			var wl Wallet
			_ = rows.Scan(&wl.ID, &wl.UserID, &wl.Currency, &wl.Balance)
			wallets = append(wallets, wl)
		}
		writeJSON(w, http.StatusOK, map[string]any{"wallets": wallets})
	})

	mux.HandleFunc("GET /api/recipients", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query("SELECT id, bank_name, account_number, currency FROM recipients WHERE user_id = $1", getUserID(r))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()

		type Recipient struct {
			ID            string `json:"id"`
			BankName      string `json:"bank_name"`
			AccountNumber string `json:"account_number"`
			Currency      string `json:"currency"`
		}
		recs := []Recipient{}
		for rows.Next() {
			var rec Recipient
			_ = rows.Scan(&rec.ID, &rec.BankName, &rec.AccountNumber, &rec.Currency)
			recs = append(recs, rec)
		}
		writeJSON(w, http.StatusOK, map[string]any{"recipients": recs})
	})

	mux.HandleFunc("GET /api/transfers", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query(`
			SELECT id, recipient_id, amount, fee, exchange_rate, payout_amount, status, COALESCE(provider_ref, '')
			FROM transfers WHERE user_id = $1 ORDER BY created_at DESC LIMIT 25`, getUserID(r))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()

		type TransferRow struct {
			ID           string            `json:"id"`
			RecipientID  string            `json:"recipient_id"`
			Amount       float64           `json:"amount"`
			Fee          float64           `json:"fee"`
			ExchangeRate float64           `json:"exchange_rate"`
			PayoutAmount float64           `json:"payout_amount"`
			Status       string            `json:"status"`
			ProviderRef  string            `json:"provider_ref"`
			Recipient    map[string]string `json:"recipient,omitempty"`
		}
		list := []TransferRow{}
		for rows.Next() {
			var t TransferRow
			_ = rows.Scan(&t.ID, &t.RecipientID, &t.Amount, &t.Fee, &t.ExchangeRate, &t.PayoutAmount, &t.Status, &t.ProviderRef)
			list = append(list, t)
		}

		for i := range list {
			var bankName, accNum, curr string
			err := conn.QueryRow("SELECT bank_name, account_number, currency FROM recipients WHERE id = $1", list[i].RecipientID).
				Scan(&bankName, &accNum, &curr)
			if err == nil {
				list[i].Recipient = map[string]string{
					"bank_name":      bankName,
					"account_number": accNum,
					"currency":       curr,
				}
			}
		}

		writeJSON(w, http.StatusOK, map[string]any{"transfers": list})
	})

	mux.HandleFunc("POST /api/quotes", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			FromCurrency string  `json:"fromCurrency"`
			ToCurrency   string  `json:"toCurrency"`
			Amount       float64 `json:"amount"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		rate, ok := quoteCache.Get(req.FromCurrency + ":" + req.ToCurrency)
		if !ok {
			rate = 1500.0
		}
		fee := math.Min(req.Amount*0.01, 6.0) + 1.5
		payoutAmount := req.Amount * rate
		quoteID := uuid.NewString()
		expiresAt := time.Now().UTC().Add(30 * time.Second)

		_, err := conn.Exec(
			"INSERT INTO fx_quotes (id, from_currency, to_currency, rate, expires_at) VALUES ($1,$2,$3,$4,$5)",
			quoteID, req.FromCurrency, req.ToCurrency, rate, expiresAt,
		)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"quoteId":      quoteID,
			"rate":         rate,
			"fee":          fee,
			"payoutAmount": payoutAmount,
			"expiresAt":    expiresAt,
		})
	})

	mux.HandleFunc("POST /api/transfers", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SenderWalletID string  `json:"senderWalletId"`
			RecipientID    string  `json:"recipientId"`
			QuoteID        string  `json:"quoteId"`
			Amount         float64 `json:"amount"`
			Fee            float64 `json:"fee"`
			ExchangeRate   float64 `json:"exchangeRate"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		transfer, err := service.ExecuteTransfer(conn, service.TransferInput{
			UserID:         getUserID(r),
			SenderWalletID: req.SenderWalletID,
			RecipientID:    req.RecipientID,
			QuoteID:        req.QuoteID,
			Amount:         req.Amount,
			Fee:            req.Fee,
			ExchangeRate:   req.ExchangeRate,
			IdempotencyKey: r.Header.Get("Idempotency-Key"),
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}

		writeJSON(w, http.StatusCreated, map[string]any{"transfer": transfer})
	})

	mux.HandleFunc("POST /webhooks/payout", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TransferID  string `json:"transferId"`
			ProviderRef string `json:"providerRef"`
			Status      string `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		_, err := conn.Exec(
			"UPDATE transfers SET status = $1, provider_ref = COALESCE(NULLIF($2, ''), provider_ref) WHERE id = $3",
			req.Status, req.ProviderRef, req.TransferID,
		)
		if err != nil && err != sql.ErrNoRows {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"received": true})
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "4000"
	}
	log.Printf("Grey Go API listening on http://localhost:%s", port)
	log.Fatal(http.ListenAndServe(":"+port, withCORS(mux)))
}
