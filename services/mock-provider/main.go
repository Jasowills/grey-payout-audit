package main

import (
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	mathrand "math/rand"
	"net/http"
	"os"
	"sync"
	"time"
)

type ProviderConfig struct {
	DelayMs     int     `json:"delayMs"`
	FailRate504 float64 `json:"failRate504"`
}

type PayoutRecord struct {
	ProviderRef   string  `json:"providerRef"`
	Reference     string  `json:"reference"`
	Amount        float64 `json:"amount"`
	Currency      string  `json:"currency"`
	AccountNumber string  `json:"accountNumber"`
	Status        string  `json:"status"`
	CreatedAt     string  `json:"createdAt"`
}

var (
	mu               sync.Mutex
	providerCfg      = ProviderConfig{DelayMs: 150, FailRate504: 0.0}
	processedPayouts = make(map[string]PayoutRecord)
	// Dedupe by caller-supplied Reference (the transfer ID), mirroring a
	// real provider that treats Reference as its idempotency key: a repeat
	// call with the same Reference returns the original payout record.
	processedByReference = make(map[string]PayoutRecord)
)

func randomRef() string {
	b := make([]byte, 6)
	_, _ = cryptorand.Read(b)
	return "PRV-" + hex.EncodeToString(b)
}

func main() {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cfg := providerCfg
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "config": cfg})
	})

	mux.HandleFunc("POST /__config", func(w http.ResponseWriter, r *http.Request) {
		var req ProviderConfig
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		providerCfg = req
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"updated": req})
	})

	mux.HandleFunc("GET /__payouts", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		list := make([]PayoutRecord, 0, len(processedPayouts))
		for _, v := range processedPayouts {
			list = append(list, v)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"count": len(list), "payouts": list})
	})

	mux.HandleFunc("GET /v1/payouts/{reference}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		rec, ok := processedByReference[r.PathValue("reference")]
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "payout not found"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"providerRef": rec.ProviderRef,
			"status":      rec.Status,
			"reference":   rec.Reference,
		})
	})

	mux.HandleFunc("POST /v1/payouts", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Reference     string  `json:"reference"`
			Amount        float64 `json:"amount"`
			Currency      string  `json:"currency"`
			AccountNumber string  `json:"accountNumber"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		mu.Lock()
		cfg := providerCfg
		mu.Unlock()

		writeExisting := func(rec PayoutRecord) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"providerRef": rec.ProviderRef,
				"status":      "COMPLETED",
			})
		}

		if cfg.DelayMs > 0 {
			time.Sleep(time.Duration(cfg.DelayMs) * time.Millisecond)
		}

		mu.Lock()
		if existing, ok := processedByReference[req.Reference]; ok && req.Reference != "" {
			mu.Unlock()
			writeExisting(existing)
			return
		}
		ref := randomRef()
		rec := PayoutRecord{
			ProviderRef:   ref,
			Reference:     req.Reference,
			Amount:        req.Amount,
			Currency:      req.Currency,
			AccountNumber: req.AccountNumber,
			Status:        "COMPLETED",
			CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		}
		processedPayouts[ref] = rec
		if req.Reference != "" {
			processedByReference[req.Reference] = rec
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if mathrand.Float64() < cfg.FailRate504 {
			w.WriteHeader(http.StatusGatewayTimeout)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Upstream banking rail gateway timeout"})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]string{
			"providerRef": ref,
			"status":      "COMPLETED",
		})
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "4005"
	}
	log.Printf("Mock Payout Provider listening on :%s", port)
	log.Fatal(http.ListenAndServe(fmt.Sprintf(":%s", port), mux))
}
