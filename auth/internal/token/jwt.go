// Package token signs access tokens as JWT with HS256. Gateway verifies them
// with the same secret, issuer and algorithm.
package token

import (
	"fmt"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/skitchen1992/Ledger/auth/domain"
)

const (
	// Issuer is the iss claim; Gateway accepts only tokens with this issuer.
	Issuer = "ledger-auth"
	// MinSecretBytes is the shortest accepted HS256 secret (256 bits).
	MinSecretBytes = 32
)

// Claims are the JWT claims: sub is the user ID, username is informational.
type Claims struct {
	Username string `json:"username"`
	jwt.RegisteredClaims
}

// HS256Issuer signs tokens that stay valid for a fixed lifetime.
type HS256Issuer struct {
	secret   []byte
	lifetime time.Duration
	now      func() time.Time
}

// NewIssuer checks the secret length and the token lifetime.
func NewIssuer(secret []byte, lifetime time.Duration) (*HS256Issuer, error) {
	if len(secret) < MinSecretBytes {
		return nil, fmt.Errorf("JWT secret must be at least %d bytes long", MinSecretBytes)
	}
	if lifetime <= 0 {
		return nil, fmt.Errorf("JWT lifetime must be positive")
	}
	return &HS256Issuer{secret: secret, lifetime: lifetime, now: time.Now}, nil
}

// Issue implements service.TokenIssuer.
func (i *HS256Issuer) Issue(user domain.User) (string, time.Duration, error) {
	now := i.now()
	claims := Claims{
		Username: user.Username,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    Issuer,
			Subject:   strconv.FormatInt(user.ID, 10),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(i.lifetime)),
		},
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(i.secret)
	if err != nil {
		return "", 0, fmt.Errorf("sign JWT: %w", err)
	}
	return signed, i.lifetime, nil
}
