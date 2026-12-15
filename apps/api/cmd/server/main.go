package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"grey-payout-api/internal/auth"
	"grey-payout-api/internal/cache"
	"grey-payout-api/internal/db"
	"grey-payout-api/internal/payout"
	"grey-payout-api/internal/service"
)

func frontendOrigin() string {
	if v := os.Getenv("FRONTEND_ORIGIN"); v != "" {
		return v
	}
	return "http://localhost:3000"
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Origin")
		if origin := r.Header.Get("Origin"); origin != "" && origin == frontendOrigin() {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func userID(r *http.Request) string {
	return auth.UserID(r.Context())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	conn := db.Connect()
	defer conn.Close()
	db.Migrate(conn)
	if os.Getenv("ALLOW_SEED_DATA") == "true" {
		db.SeedDemo(conn)
	}

	// Bearer-token auth for all /api routes. Prefer JWKS (RS256); fall back
	// to an HS256 secret for single-issuer deployments. With neither
	// configured the verifier rejects everything (fail closed).
	var verifier *auth.Verifier
	if jwksURL := os.Getenv("AUTH_JWKS_URL"); jwksURL != "" {
		v, err := auth.NewJWKS(jwksURL, os.Getenv("AUTH_JWT_ISSUER"), os.Getenv("AUTH_JWT_AUDIENCE"))
		if err != nil {
			log.Fatalf("failed to configure JWKS auth: %v", err)
		}
		verifier = v
	} else if secret := os.Getenv("AUTH_JWT_SECRET"); secret != "" {
		verifier = auth.NewHS256(secret, os.Getenv("AUTH_JWT_ISSUER"), os.Getenv("AUTH_JWT_AUDIENCE"))
	} else {
		log.Printf("WARNING: neither AUTH_JWKS_URL nor AUTH_JWT_SECRET set; /api routes will reject all requests")
	}

	quoteCache := cache.NewQuoteCache()
	mux := http.NewServeMux()
	api := http.NewServeMux()
	mux.Handle("/api/", verifier.Middleware(api))

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	api.HandleFunc("GET /api/wallets", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query("SELECT id, user_id, currency, balance FROM wallets WHERE user_id = $1", userID(r))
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

	api.HandleFunc("GET /api/recipients", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query("SELECT id, bank_name, account_number, currency FROM recipients WHERE user_id = $1", userID(r))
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

	api.HandleFunc("GET /api/transfers", func(w http.ResponseWriter, r *http.Request) {
		rows, err := conn.Query(`
			SELECT id, recipient_id, amount, fee, exchange_rate, payout_amount, status, COALESCE(provider_ref, '')
			FROM transfers WHERE user_id = $1 ORDER BY created_at DESC LIMIT 25`, userID(r))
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
			err := conn.QueryRow("SELECT bank_name, account_number, currency FROM recipients WHERE id = $1 AND user_id = $2", list[i].RecipientID, userID(r)).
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

	api.HandleFunc("POST /api/quotes", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			FromCurrency string  `json:"fromCurrency"`
			ToCurrency   string  `json:"toCurrency"`
			Amount       float64 `json:"amount"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if math.IsNaN(req.Amount) || math.IsInf(req.Amount, 0) || req.Amount <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "amount must be positive"})
			return
		}

		rate, ok := quoteCache.Get(req.FromCurrency + ":" + req.ToCurrency)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported currency pair"})
			return
		}
		fee := math.Min(req.Amount*0.01, 6.0) + 1.5
		payoutAmount := req.Amount * rate
		quoteID := uuid.NewString()
		expiresAt := time.Now().UTC().Add(30 * time.Second)

		_, err := conn.Exec(
			"INSERT INTO fx_quotes (id, user_id, from_currency, to_currency, rate, amount, fee, payout_amount, expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)",
			quoteID, userID(r), req.FromCurrency, req.ToCurrency, rate, req.Amount, fee, payoutAmount, expiresAt,
		)
		if err != nil {
			log.Printf("quote insert failed: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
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

	api.HandleFunc("POST /api/transfers", func(w http.ResponseWriter, r *http.Request) {
		// Pricing is resolved server-side from the quote; any amount/fee/
		// exchangeRate fields a client sends are ignored.
		var req struct {
			SenderWalletID string `json:"senderWalletId"`
			RecipientID    string `json:"recipientId"`
			QuoteID        string `json:"quoteId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}

		idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if idempotencyKey == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Idempotency-Key header is required"})
			return
		}
		if len(idempotencyKey) > 128 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Idempotency-Key header is too long"})
			return
		}

		transfer, err := service.ExecuteTransfer(conn, service.TransferInput{
			UserID:         userID(r),
			SenderWalletID: req.SenderWalletID,
			RecipientID:    req.RecipientID,
			QuoteID:        req.QuoteID,
			IdempotencyKey: idempotencyKey,
		})
		if err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, service.ErrIdempotencyConflict), errors.Is(err, service.ErrQuoteConsumed):
				status = http.StatusConflict
			case errors.Is(err, service.ErrIdempotencyKeyRequired),
				errors.Is(err, service.ErrQuoteExpired),
				errors.Is(err, service.ErrQuoteMismatch),
				errors.Is(err, service.ErrInsufficientFunds):
				status = http.StatusBadRequest
			case errors.Is(err, service.ErrWalletNotFound),
				errors.Is(err, service.ErrRecipientNotFound),
				errors.Is(err, service.ErrQuoteNotFound):
				status = http.StatusNotFound
			}
			if status == http.StatusInternalServerError {
				log.Printf("transfer failed: %v", err)
				writeJSON(w, status, map[string]string{"error": "internal server error"})
			} else {
				writeJSON(w, status, map[string]string{"error": err.Error()})
			}
			return
		}

		if transfer.Status == "PROCESSING" || transfer.Status == "QUEUED" || transfer.Status == "PENDING" {
			writeJSON(w, http.StatusAccepted, map[string]any{"transfer": transfer})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"transfer": transfer})
	})

	mux.HandleFunc("POST /webhooks/payout", func(w http.ResponseWriter, r *http.Request) {
		secret := os.Getenv("PAYOUT_WEBHOOK_SECRET")
		if secret == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "webhook not configured"})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unreadable body"})
			return
		}
		if err := payout.VerifyWebhookSignature(secret,
			r.Header.Get("X-Payout-Timestamp"), r.Header.Get("X-Payout-Signature"),
			body, time.Now().UTC()); err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid signature"})
			return
		}
		var req struct {
			TransferID  string `json:"transferId"`
			ProviderRef string `json:"providerRef"`
			Status      string `json:"status"`
		}
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
			return
		}
		transfer, err := service.ApplyPayoutWebhook(conn, req.TransferID, req.ProviderRef, req.Status)
		if err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, sql.ErrNoRows):
				status = http.StatusNotFound
			case errors.Is(err, service.ErrInvalidTransition):
				status = http.StatusConflict
			case errors.Is(err, service.ErrValidation), errors.Is(err, service.ErrProviderRefMismatch):
				status = http.StatusBadRequest
			}
			if status == http.StatusInternalServerError {
				log.Printf("webhook apply failed: %v", err)
				writeJSON(w, status, map[string]string{"error": "internal server error"})
			} else {
				writeJSON(w, status, map[string]string{"error": err.Error()})
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "transfer": transfer})
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "4000"
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Reconciler: resolves transfers whose dispatch lease expired (crash,
	// deploy, ambiguous provider outcome). Safe concurrently across
	// replicas — leasing admits one resolver per transfer.
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := service.ReconcileStuckTransfers(conn, 20); err != nil {
					log.Printf("reconcile failed: %v", err)
				}
			}
		}
	}()

	srv := &http.Server{Addr: ":" + port, Handler: withCORS(mux)}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	log.Printf("Grey Go API listening on http://localhost:%s", port)
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server failed: %v", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}
}
