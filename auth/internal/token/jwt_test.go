package token

import (
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/skitchen1992/Ledger/auth/domain"
)

var testSecret = []byte("auth-test-secret-of-32-bytes-min")

func TestIssueSignsHS256TokenGatewayCanVerify(t *testing.T) {
	issuer, err := NewIssuer(testSecret, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	issuer.now = func() time.Time { return now }
	signed, lifetime, err := issuer.Issue(domain.User{ID: 42, Username: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if lifetime != 2*time.Hour {
		t.Errorf("lifetime = %s, want 2h", lifetime)
	}

	// Parse the way Gateway does, with the clock at the issue time.
	claims := &Claims{}
	token, err := jwt.ParseWithClaims(signed, claims, func(*jwt.Token) (any, error) { return testSecret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("ledger-auth"), jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(func() time.Time { return now }))
	if err != nil || !token.Valid {
		t.Fatalf("token does not verify: %v", err)
	}
	if claims.Subject != "42" || claims.Username != "alice" {
		t.Errorf("sub = %q, username = %q; want 42 and alice", claims.Subject, claims.Username)
	}
	if !claims.IssuedAt.Equal(now) || !claims.ExpiresAt.Equal(now.Add(2*time.Hour)) {
		t.Errorf("iat = %v, exp = %v; want %v and two hours later", claims.IssuedAt, claims.ExpiresAt, now)
	}

	// The same token is rejected after exp and with another secret.
	if _, err := jwt.ParseWithClaims(signed, &Claims{}, func(*jwt.Token) (any, error) { return testSecret, nil },
		jwt.WithTimeFunc(func() time.Time { return now.Add(2*time.Hour + time.Second) })); err == nil {
		t.Error("token is still valid after its lifetime")
	}
	if _, err := jwt.ParseWithClaims(signed, &Claims{}, func(*jwt.Token) (any, error) {
		return []byte("another-secret-of-at-least-32-bytes"), nil
	}); err == nil {
		t.Error("token verifies with a foreign secret")
	}
}

func TestNewIssuerChecksConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		secret   []byte
		lifetime time.Duration
		valid    bool
	}{
		{name: "valid", secret: testSecret, lifetime: time.Minute, valid: true},
		{name: "empty secret", secret: nil, lifetime: time.Minute},
		{name: "short secret", secret: []byte(strings.Repeat("s", MinSecretBytes-1)), lifetime: time.Minute},
		{name: "zero lifetime", secret: testSecret, lifetime: 0},
		{name: "negative lifetime", secret: testSecret, lifetime: -time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer, err := NewIssuer(tc.secret, tc.lifetime)
			if (err == nil) != tc.valid || (issuer != nil) != tc.valid {
				t.Errorf("NewIssuer = %v, %v; want valid=%t", issuer, err, tc.valid)
			}
		})
	}
}
