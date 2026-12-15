package payout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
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

// Error describes a failed provider call. Ambiguous distinguishes a
// definite rejection (the provider will not have paid out) from a failure
// where the payout may already have been accepted (5xx, timeout, transport
// error). Callers must not refund or re-dispatch on ambiguous errors.
type Error struct {
	StatusCode int // 0 when no HTTP response was received
	Ambiguous  bool
	Err        error
}

func (e *Error) Error() string {
	if e.StatusCode != 0 {
		return fmt.Sprintf("payout provider failed (%d): %v", e.StatusCode, e.Err)
	}
	return fmt.Sprintf("payout provider failed: %v", e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// IsDefinite reports whether err is a provider rejection that can be
// treated as "no payout happened" (safe to fail + refund the transfer).
// Everything else — 5xx, 408/429, transport errors, untyped errors — is
// ambiguous and must be treated as possibly paid.
func IsDefinite(err error) bool {
	var perr *Error
	if !errors.As(err, &perr) {
		return false
	}
	if perr.Ambiguous {
		return false
	}
	if perr.StatusCode == http.StatusRequestTimeout || perr.StatusCode == http.StatusTooManyRequests {
		return false
	}
	return perr.StatusCode >= 400 && perr.StatusCode < 500
}

var httpClient = &http.Client{Timeout: 10 * time.Second}

var ErrNotFound = errors.New("payout not found")

func baseURL() string {
	if v := os.Getenv("PAYOUT_PROVIDER_URL"); v != "" {
		return v
	}
	return "http://localhost:4005"
}

func SendPayout(req PayoutRequest) (*PayoutResponse, error) {
	return SendPayoutContext(context.Background(), req)
}

func SendPayoutContext(ctx context.Context, req PayoutRequest) (*PayoutResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, &Error{Err: err}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL()+"/v1/payouts", bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Ambiguous: true, Err: err}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		// No response received: the provider may still have accepted the
		// payout (e.g. it recorded then timed out). Ambiguous.
		return nil, &Error{Ambiguous: true, Err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &Error{
			StatusCode: resp.StatusCode,
			Ambiguous:  resp.StatusCode >= 500,
			Err:        fmt.Errorf("%s", string(raw)),
		}
	}

	var out PayoutResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, &Error{Ambiguous: true, Err: err}
	}
	return &out, nil
}

// GetPayoutByReference asks the provider for the payout it recorded under
// our transfer ID. A 404 is returned as an error wrapping ErrNotFound; its
// authoritativeness (never accepted vs. not yet replicated) is a provider
// contract the caller must respect with a grace period.
func GetPayoutByReference(ctx context.Context, reference string) (*PayoutResponse, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
		baseURL()+"/v1/payouts/"+url.PathEscape(reference), nil)
	if err != nil {
		return nil, &Error{Ambiguous: true, Err: err}
	}
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, &Error{Ambiguous: true, Err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, &Error{StatusCode: resp.StatusCode, Err: ErrNotFound}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &Error{
			StatusCode: resp.StatusCode,
			Ambiguous:  resp.StatusCode >= 500,
			Err:        fmt.Errorf("%s", string(raw)),
		}
	}
	var out PayoutResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, &Error{Ambiguous: true, Err: err}
	}
	return &out, nil
}
