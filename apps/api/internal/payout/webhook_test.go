package payout

import (
	"strconv"
	"testing"
	"time"
)

func TestWebhookSignatureValidAndInvalidCases(t *testing.T) {
	secret := "webhook-test-secret"
	body := []byte(`{"transferId":"t1","status":"COMPLETED"}`)
	now := time.Now().UTC().Truncate(time.Second)
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := SignWebhook(secret, ts, body)

	if err := VerifyWebhookSignature(secret, ts, sig, body, now); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if err := VerifyWebhookSignature(secret, ts, sig, []byte(`{"tampered":true}`), now); err == nil {
		t.Fatal("tampered body accepted")
	}
	if err := VerifyWebhookSignature("wrong-secret", ts, sig, body, now); err == nil {
		t.Fatal("wrong secret accepted")
	}
	stale := strconv.FormatInt(now.Add(-time.Hour).Unix(), 10)
	if err := VerifyWebhookSignature(secret, stale, SignWebhook(secret, stale, body), body, now); err == nil {
		t.Fatal("stale timestamp accepted")
	}
	if err := VerifyWebhookSignature(secret, "not-a-number", sig, body, now); err == nil {
		t.Fatal("malformed timestamp accepted")
	}
}
