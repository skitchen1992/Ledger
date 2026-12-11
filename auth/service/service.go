// Package service implements registration and login: credential rules, bcrypt
// password hashes and access tokens. Storage and token signing are reached only
// through the domain repository and the TokenIssuer interface.
package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/skitchen1992/Ledger/auth/domain"
	"golang.org/x/crypto/bcrypt"
)

// TokenIssuer signs an access token for an authenticated user.
type TokenIssuer interface {
	// Issue returns the signed token and how long it stays valid.
	Issue(user domain.User) (token string, lifetime time.Duration, err error)
}

// Token is the result of a successful login.
type Token struct {
	AccessToken string
	ExpiresIn   time.Duration
}

// Service registers users and logs them in.
type Service struct {
	users  domain.UserRepository
	tokens TokenIssuer
	cost   int
	// dummyHash is compared for unknown users, so a login with an unknown
	// username takes as long as one with a wrong password.
	dummyHash []byte
}

// New creates the service. cost is the bcrypt work factor: bcrypt.DefaultCost
// in production, bcrypt.MinCost in tests.
func New(users domain.UserRepository, tokens TokenIssuer, cost int) (*Service, error) {
	if cost < bcrypt.MinCost || cost > bcrypt.MaxCost {
		return nil, fmt.Errorf("bcrypt cost must be between %d and %d", bcrypt.MinCost, bcrypt.MaxCost)
	}
	dummyHash, err := bcrypt.GenerateFromPassword([]byte("password of no registered user"), cost)
	if err != nil {
		return nil, fmt.Errorf("prepare password hashing: %w", err)
	}
	return &Service{users: users, tokens: tokens, cost: cost, dummyHash: dummyHash}, nil
}

// Register validates the credentials, stores the bcrypt hash of the password
// and returns the new user with its normalized username.
func (s *Service) Register(ctx context.Context, username, password string) (domain.User, error) {
	username = domain.NormalizeUsername(username)
	if err := domain.ValidateUsername(username); err != nil {
		return domain.User{}, err
	}
	if err := domain.ValidatePassword(password); err != nil {
		return domain.User{}, err
	}
	// Hashing is deliberately slow: do not start it for an abandoned request.
	if err := ctx.Err(); err != nil {
		return domain.User{}, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), s.cost)
	if err != nil {
		return domain.User{}, fmt.Errorf("hash password: %w", err)
	}
	user, err := s.users.Create(ctx, username, hash)
	if err != nil {
		return domain.User{}, fmt.Errorf("create user: %w", err)
	}
	return user, nil
}

// Login checks the password and issues an access token. An unknown user and a
// wrong password both give ErrInvalidCredentials; storage failures are
// returned as they are, not disguised as bad credentials.
func (s *Service) Login(ctx context.Context, username, password string) (Token, error) {
	username = domain.NormalizeUsername(username)
	if username == "" || password == "" {
		return Token{}, fmt.Errorf("%w: username and password are required", domain.ErrInvalidInput)
	}
	// Such an account cannot exist, and the length is known to the client:
	// rejecting it at once reveals nothing about registered users.
	if domain.ValidateUsername(username) != nil || len(password) > domain.MaxPasswordBytes {
		return Token{}, domain.ErrInvalidCredentials
	}
	user, found, err := s.users.FindByUsername(ctx, username)
	if err != nil {
		return Token{}, fmt.Errorf("find user: %w", err)
	}
	hash := s.dummyHash
	if found {
		hash = user.PasswordHash
	}
	err = bcrypt.CompareHashAndPassword(hash, []byte(password))
	if err != nil && !errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
		return Token{}, fmt.Errorf("check password of user %d: %w", user.ID, err)
	}
	if err != nil || !found {
		return Token{}, domain.ErrInvalidCredentials
	}
	if err := ctx.Err(); err != nil {
		return Token{}, err
	}
	token, lifetime, err := s.tokens.Issue(user)
	if err != nil {
		return Token{}, fmt.Errorf("issue token: %w", err)
	}
	return Token{AccessToken: token, ExpiresIn: lifetime}, nil
}
