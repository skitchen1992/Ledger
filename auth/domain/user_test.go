package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeUsername(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{input: "alice", want: "alice"},
		{input: "  Alice\t", want: "alice"},
		{input: "Alice@Example.COM", want: "alice@example.com"},
		{input: "Иван", want: "иван"},
		{input: "   ", want: ""},
	} {
		if got := NormalizeUsername(tc.input); got != tc.want {
			t.Errorf("NormalizeUsername(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestValidateUsername(t *testing.T) {
	for _, tc := range []struct {
		name     string
		username string
		valid    bool
	}{
		{name: "latin", username: "alice", valid: true},
		{name: "cyrillic", username: "иван", valid: true},
		{name: "e-mail", username: "alice+budget@example.com", valid: true},
		{name: "allowed punctuation", username: "a.b_c-d", valid: true},
		{name: "minimum length", username: "abc", valid: true},
		{name: "maximum length in characters", username: strings.Repeat("ж", MaxUsernameLength), valid: true},
		{name: "empty", username: ""},
		{name: "too short", username: "ab"},
		{name: "too long", username: strings.Repeat("a", MaxUsernameLength+1)},
		{name: "inner space", username: "alice smith"},
		{name: "NUL", username: "alice\x00"},
		{name: "slash", username: "alice/bob"},
		{name: "quote", username: "alice'"},
		{name: "invalid UTF-8", username: "ali\xffce"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateUsername(tc.username)
			if tc.valid && err != nil {
				t.Errorf("ValidateUsername(%q) = %v, want nil", tc.username, err)
			}
			if !tc.valid && !errors.Is(err, ErrInvalidInput) {
				t.Errorf("ValidateUsername(%q) = %v, want ErrInvalidInput", tc.username, err)
			}
		})
	}
}

func TestValidatePassword(t *testing.T) {
	for _, tc := range []struct {
		name     string
		password string
		valid    bool
	}{
		{name: "minimum bytes", password: "12345678", valid: true},
		{name: "spaces are kept", password: "  pass  ", valid: true},
		{name: "bcrypt limit", password: strings.Repeat("p", MaxPasswordBytes), valid: true},
		// 4 Cyrillic letters are 8 bytes: the limit counts bytes, like bcrypt.
		{name: "multibyte minimum", password: "паро", valid: true},
		{name: "empty", password: ""},
		{name: "too short", password: "1234567"},
		{name: "over bcrypt limit", password: strings.Repeat("p", MaxPasswordBytes+1)},
		{name: "multibyte over limit", password: strings.Repeat("ж", MaxPasswordBytes/2+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePassword(tc.password)
			if tc.valid && err != nil {
				t.Errorf("ValidatePassword(%d bytes) = %v, want nil", len(tc.password), err)
			}
			if !tc.valid && !errors.Is(err, ErrInvalidInput) {
				t.Errorf("ValidatePassword(%d bytes) = %v, want ErrInvalidInput", len(tc.password), err)
			}
		})
	}
}
