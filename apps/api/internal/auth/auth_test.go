package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const testSecret = "test-secret-for-auth-tests-only-0123456789"
const testIssuer = "https://issuer.test"
const testAudience = "grey-api"

func signHS256(t *testing.T, claims jwt.RegisteredClaims, secret string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := tok.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return s
}

func validClaims(subject string) jwt.RegisteredClaims {
	return jwt.RegisteredClaims{
		Subject:   subject,
		Issuer:    testIssuer,
		Audience:  jwt.ClaimStrings{testAudience},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
	}
}

func TestHS256ValidToken(t *testing.T) {
	v := NewHS256(testSecret, testIssuer, testAudience)
	sub := uuid.NewString()
	got, err := v.Verify(signHS256(t, validClaims(sub), testSecret))
	if err != nil {
		t.Fatalf("verify valid: %v", err)
	}
	if got != sub {
		t.Fatalf("subject=%q want %q", got, sub)
	}
}

func TestHS256RejectsWrongSecretExpiredAndNoExp(t *testing.T) {
	v := NewHS256(testSecret, testIssuer, testAudience)
	sub := uuid.NewString()

	if _, err := v.Verify(signHS256(t, validClaims(sub), "wrong-secret-wrong-secret-012345")); err == nil {
		t.Fatal("wrong secret accepted")
	}
	expired := validClaims(sub)
	expired.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Hour))
	if _, err := v.Verify(signHS256(t, expired, testSecret)); err == nil {
		t.Fatal("expired token accepted")
	}
	noExp := validClaims(sub)
	noExp.ExpiresAt = nil
	if _, err := v.Verify(signHS256(t, noExp, testSecret)); err == nil {
		t.Fatal("token without exp accepted")
	}
	badSub := validClaims("not-a-uuid")
	if _, err := v.Verify(signHS256(t, badSub, testSecret)); err == nil {
		t.Fatal("non-UUID subject accepted")
	}
}

func TestMiddlewareRejectsMissingAndAcceptsValid(t *testing.T) {
	v := NewHS256(testSecret, testIssuer, testAudience)
	sub := uuid.NewString()
	called := false
	handler := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if UserID(r.Context()) != sub {
			t.Errorf("context user=%q want %q", UserID(r.Context()), sub)
		}
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/wallets", nil))
	if rec.Code != http.StatusUnauthorized || called {
		t.Fatalf("no token: code=%d called=%v want 401/false", rec.Code, called)
	}

	called = false
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/wallets", nil)
	req.Header.Set("Authorization", "Bearer "+signHS256(t, validClaims(sub), testSecret))
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !called {
		t.Fatalf("valid token: code=%d called=%v want 200/true", rec.Code, called)
	}
}

func TestJWKSRS256(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	jwksDoc := map[string]any{"keys": []map[string]any{{
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"kid": "test-key-1",
		"n":   base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.PublicKey.E)).Bytes()),
	}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jwksDoc)
	}))
	defer srv.Close()

	v, err := NewJWKS(srv.URL, testIssuer, testAudience)
	if err != nil {
		t.Fatalf("NewJWKS: %v", err)
	}
	sub := uuid.NewString()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, validClaims(sub))
	tok.Header["kid"] = "test-key-1"
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign RS256: %v", err)
	}
	got, err := v.Verify(signed)
	if err != nil {
		t.Fatalf("verify RS256 via JWKS: %v", err)
	}
	if got != sub {
		t.Fatalf("subject=%q want %q", got, sub)
	}
}
