package payout

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"time"
)

// Webhook signatures are HMAC-SHA256 over "<timestamp>.<raw body>", hex
// encoded, sent in X-Payout-Signature with the unix timestamp in
// X-Payout-Timestamp. This is the provider contract this codebase codes
// against; if the real provider differs, only this file (and its tests'
// fixtures) should need to change.
const WebhookTolerance = 5 * time.Minute

var ErrInvalidWebhookSignature = errors.New("invalid webhook signature")

func SignWebhook(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func VerifyWebhookSignature(secret, timestamp, signature string, body []byte, now time.Time) error {
	if secret == "" || signature == "" {
		return ErrInvalidWebhookSignature
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return ErrInvalidWebhookSignature
	}
	sent := time.Unix(ts, 0)
	if now.Sub(sent) > WebhookTolerance || sent.Sub(now) > WebhookTolerance {
		return ErrInvalidWebhookSignature
	}
	expected := SignWebhook(secret, timestamp, body)
	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return ErrInvalidWebhookSignature
	}
	return nil
}
