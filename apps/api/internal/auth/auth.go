package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MicahParks/keyfunc/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

type contextKey struct{}

// Verifier validates bearer JWTs for one issuer. Configure exactly one key
// source: an OIDC JWKS URL (RS256, preferred) or an HS256 shared secret for
// deployments whose issuer signs symmetrically.
type Verifier struct {
	keyfunc  jwt.Keyfunc
	issuer   string
	audience string
	methods  []string
}

func NewHS256(secret, issuer, audience string) *Verifier {
	return &Verifier{
		keyfunc: func(t *jwt.Token) (any, error) {
			if t.Method.Alg() != "HS256" {
				return nil, errors.New("unexpected signing method")
			}
			return []byte(secret), nil
		},
		issuer: issuer, audience: audience, methods: []string{"HS256"},
	}
}

func NewJWKS(url, issuer, audience string) (*Verifier, error) {
	jwks, err := keyfunc.Get(url, keyfunc.Options{
		Ctx:               context.Background(),
		RefreshInterval:   time.Hour,
		RefreshRateLimit:  5 * time.Minute,
		RefreshTimeout:    10 * time.Second,
		RefreshUnknownKID: true,
	})
	if err != nil {
		return nil, err
	}
	return &Verifier{
		keyfunc: jwks.Keyfunc,
		issuer:  issuer, audience: audience, methods: []string{"RS256"},
	}, nil
}

func (v *Verifier) Verify(tokenString string) (string, error) {
	if v == nil || v.keyfunc == nil {
		return "", errors.New("auth verifier not configured")
	}
	opts := []jwt.ParserOption{
		jwt.WithValidMethods(v.methods),
		jwt.WithExpirationRequired(),
	}
	if v.issuer != "" {
		opts = append(opts, jwt.WithIssuer(v.issuer))
	}
	if v.audience != "" {
		opts = append(opts, jwt.WithAudience(v.audience))
	}
	var claims jwt.RegisteredClaims
	token, err := jwt.ParseWithClaims(tokenString, &claims, v.keyfunc, opts...)
	if err != nil || !token.Valid {
		return "", errors.New("invalid token")
	}
	subject := strings.TrimSpace(claims.Subject)
	if _, err := uuid.Parse(subject); err != nil {
		return "", errors.New("invalid token subject")
	}
	return subject, nil
}

// Middleware requires a valid bearer token and stores its subject (the
// users.id UUID) in the request context.
func (v *Verifier) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		tokenString, ok := strings.CutPrefix(header, "Bearer ")
		userID := ""
		if ok {
			userID, _ = v.Verify(strings.TrimSpace(tokenString))
		}
		if userID == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), contextKey{}, userID)))
	})
}

func UserID(ctx context.Context) string {
	if id, ok := ctx.Value(contextKey{}).(string); ok {
		return id
	}
	return ""
}
