// Package domain holds the Auth user model, credential rules and the storage
// contract. It does not depend on gRPC, SQL, bcrypt or JWT.
package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MinUsernameLength = 3
	MaxUsernameLength = 64
	MinPasswordBytes  = 8
	// MaxPasswordBytes is the longest input bcrypt hashes without truncation.
	MaxPasswordBytes = 72
)

var (
	// ErrInvalidInput marks a request that breaks the credential rules.
	ErrInvalidInput = errors.New("invalid input")
	// ErrUserExists reports that the normalized username is already registered.
	ErrUserExists = errors.New("user already exists")
	// ErrInvalidCredentials is returned for an unknown user and a wrong password
	// alike, so a client cannot learn which usernames exist.
	ErrInvalidCredentials = errors.New("invalid username or password")
)

// User is a registered account. PasswordHash is a bcrypt hash; the password
// itself is never stored.
type User struct {
	ID           int64
	Username     string
	PasswordHash []byte
}

// UserRepository stores users. Implementations do not validate credentials.
type UserRepository interface {
	// Create stores a user and returns it with the assigned ID. A taken
	// username gives an error that matches ErrUserExists.
	Create(ctx context.Context, username string, passwordHash []byte) (User, error)
	// FindByUsername returns found == false without an error when there is no
	// such user; any other failure is returned as an error.
	FindByUsername(ctx context.Context, username string) (user User, found bool, err error)
}

// NormalizeUsername trims surrounding white space and lowercases the login, so
// "Alice" and " alice" name the same account.
func NormalizeUsername(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

// ValidateUsername checks a normalized username: 3–64 characters, only
// letters, digits and . _ - @ + (an e-mail address is a valid username).
func ValidateUsername(username string) error {
	if !utf8.ValidString(username) {
		return invalid("username must be valid UTF-8")
	}
	if length := utf8.RuneCountInString(username); length < MinUsernameLength || length > MaxUsernameLength {
		return invalid(fmt.Sprintf("username must be %d to %d characters long", MinUsernameLength, MaxUsernameLength))
	}
	for _, r := range username {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._-@+", r) {
			return invalid("username may contain only letters, digits and . _ - @ +")
		}
	}
	return nil
}

// ValidatePassword checks the password length in bytes: bcrypt does not
// accept more than MaxPasswordBytes.
func ValidatePassword(password string) error {
	if len(password) < MinPasswordBytes || len(password) > MaxPasswordBytes {
		return invalid(fmt.Sprintf("password must be %d to %d bytes long", MinPasswordBytes, MaxPasswordBytes))
	}
	return nil
}

func invalid(message string) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, message)
}
