package payout

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func fakeProvider(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"provider says no"}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("PAYOUT_PROVIDER_URL", srv.URL)
	return srv
}

func TestDefiniteRejectionIsClassified(t *testing.T) {
	fakeProvider(t, http.StatusBadRequest)
	_, err := SendPayout(PayoutRequest{Reference: "t1", Amount: 100, Currency: "NGN", AccountNumber: "0123"})
	if err == nil {
		t.Fatal("expected error")
	}
	if !IsDefinite(err) {
		t.Fatalf("400 should be definite, got %v", err)
	}
}

func TestServerErrorIsAmbiguous(t *testing.T) {
	fakeProvider(t, http.StatusGatewayTimeout)
	_, err := SendPayout(PayoutRequest{Reference: "t1", Amount: 100, Currency: "NGN", AccountNumber: "0123"})
	if err == nil {
		t.Fatal("expected error")
	}
	if IsDefinite(err) {
		t.Fatalf("504 must be ambiguous (may have been recorded), got %v", err)
	}
}

func TestTransportErrorIsAmbiguous(t *testing.T) {
	srv := fakeProvider(t, http.StatusOK)
	srv.Close() // connection refused from now on
	_, err := SendPayout(PayoutRequest{Reference: "t1", Amount: 100, Currency: "NGN", AccountNumber: "0123"})
	if err == nil {
		t.Fatal("expected error")
	}
	if IsDefinite(err) {
		t.Fatalf("transport error must be ambiguous, got %v", err)
	}
}
