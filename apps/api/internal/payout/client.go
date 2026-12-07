package payout

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
)

type PayoutRequest struct {
	Reference     string  `json:"reference"`
	Amount        float64 `json:"amount"`
	Currency      string  `json:"currency"`
	AccountNumber string  `json:"accountNumber"`
}

type PayoutResponse struct {
	ProviderRef string `json:"providerRef"`
	Status      string `json:"status"`
}

func SendPayout(req PayoutRequest) (*PayoutResponse, error) {
	baseURL := os.Getenv("PAYOUT_PROVIDER_URL")
	if baseURL == "" {
		baseURL = "http://localhost:4005"
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	resp, err := http.Post(baseURL+"/v1/payouts", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("payout provider failed (%d): %s", resp.StatusCode, string(raw))
	}

	var out PayoutResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}
