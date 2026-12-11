package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skitchen1992/Ledger/auth/domain"
	"golang.org/x/crypto/bcrypt"
)

// memoryUsers is an in-memory domain.UserRepository with failure injection.
type memoryUsers struct {
	mu      sync.Mutex
	users   []domain.User
	failErr error
}

func (m *memoryUsers) Create(_ context.Context, username string, passwordHash []byte) (domain.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failErr != nil {
		return domain.User{}, m.failErr
	}
	for _, user := range m.users {
		if user.Username == username {
			return domain.User{}, domain.ErrUserExists
		}
	}
	user := domain.User{ID: int64(len(m.users) + 1), Username: username, PasswordHash: passwordHash}
	m.users = append(m.users, user)
	return user, nil
}

func (m *memoryUsers) FindByUsername(_ context.Context, username string) (domain.User, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failErr != nil {
		return domain.User{}, false, m.failErr
	}
	for _, user := range m.users {
		if user.Username == username {
			return user, true, nil
		}
	}
	return domain.User{}, false, nil
}

func (m *memoryUsers) stored() []domain.User {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]domain.User(nil), m.users...)
}

// recordingIssuer returns a token that names the user and remembers the call.
type recordingIssuer struct {
	issued  []domain.User
	failErr error
}

func (i *recordingIssuer) Issue(user domain.User) (string, time.Duration, error) {
	if i.failErr != nil {
		return "", 0, i.failErr
	}
	i.issued = append(i.issued, user)
	return "token-for-" + user.Username, time.Hour, nil
}

func newTestService(t *testing.T) (*Service, *memoryUsers, *recordingIssuer) {
	t.Helper()
	users, issuer := &memoryUsers{}, &recordingIssuer{}
	s, err := New(users, issuer, bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return s, users, issuer
}

func TestRegisterStoresNormalizedUserWithBcryptHash(t *testing.T) {
	s, users, _ := newTestService(t)
	user, err := s.Register(context.Background(), "  Alice@Example.com ", "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if user.ID != 1 || user.Username != "alice@example.com" {
		t.Errorf("registered user = %+v, want ID 1 and the normalized username", user)
	}
	stored := users.stored()
	if len(stored) != 1 {
		t.Fatalf("stored users = %d, want 1", len(stored))
	}
	if strings.Contains(string(stored[0].PasswordHash), "correct horse") {
		t.Fatal("the password is stored in plain text")
	}
	if err := bcrypt.CompareHashAndPassword(stored[0].PasswordHash, []byte("correct horse")); err != nil {
		t.Errorf("stored hash does not match the password: %v", err)
	}
}

func TestRegisterRejectsInvalidCredentialsWithoutStoring(t *testing.T) {
	for _, tc := range []struct{ name, username, password string }{
		{name: "empty username", username: "", password: "password1"},
		{name: "blank username", username: "   ", password: "password1"},
		{name: "short username", username: "al", password: "password1"},
		{name: "space inside username", username: "alice smith", password: "password1"},
		{name: "short password", username: "alice", password: "short"},
		{name: "password over bcrypt limit", username: "alice", password: strings.Repeat("p", domain.MaxPasswordBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, users, _ := newTestService(t)
			if _, err := s.Register(context.Background(), tc.username, tc.password); !errors.Is(err, domain.ErrInvalidInput) {
				t.Errorf("Register error = %v, want ErrInvalidInput", err)
			}
			if stored := users.stored(); len(stored) != 0 {
				t.Errorf("stored users = %+v, want none", stored)
			}
		})
	}
}

func TestRegisterRejectsTakenUsernameCaseInsensitively(t *testing.T) {
	s, users, _ := newTestService(t)
	if _, err := s.Register(context.Background(), "alice", "password1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Register(context.Background(), " ALICE", "password2"); !errors.Is(err, domain.ErrUserExists) {
		t.Errorf("second Register error = %v, want ErrUserExists", err)
	}
	if stored := users.stored(); len(stored) != 1 {
		t.Errorf("stored users = %d, want the first account only", len(stored))
	}
}

func TestRegisterReturnsStorageFailure(t *testing.T) {
	s, users, _ := newTestService(t)
	storageErr := errors.New("connection reset")
	users.failErr = storageErr
	_, err := s.Register(context.Background(), "alice", "password1")
	if !errors.Is(err, storageErr) || errors.Is(err, domain.ErrInvalidInput) || errors.Is(err, domain.ErrUserExists) {
		t.Errorf("Register error = %v, want the storage failure only", err)
	}
}

func TestRegisterSkipsHashingForCanceledRequest(t *testing.T) {
	s, users, _ := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Register(ctx, "alice", "password1"); !errors.Is(err, context.Canceled) {
		t.Errorf("Register error = %v, want context.Canceled", err)
	}
	if stored := users.stored(); len(stored) != 0 {
		t.Errorf("stored users = %+v, want none", stored)
	}
}

func TestLoginIssuesTokenForCorrectPassword(t *testing.T) {
	s, _, issuer := newTestService(t)
	registered, err := s.Register(context.Background(), "alice", "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	// The username is normalized the same way as on registration.
	token, err := s.Login(context.Background(), " Alice ", "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if token.AccessToken != "token-for-alice" || token.ExpiresIn != time.Hour {
		t.Errorf("token = %+v, want the issuer's token and lifetime", token)
	}
	if len(issuer.issued) != 1 || issuer.issued[0].ID != registered.ID {
		t.Errorf("issued for %+v, want user %d", issuer.issued, registered.ID)
	}
}

func TestLoginRejectsWrongCredentialsAlike(t *testing.T) {
	for _, tc := range []struct{ name, username, password string }{
		{name: "wrong password", username: "alice", password: "wrong password"},
		{name: "password differs in case", username: "alice", password: "CORRECT HORSE"},
		{name: "unknown user", username: "bob", password: "correct horse"},
		// The dummy hash of unknown users must not let its own password in.
		{name: "unknown user with the dummy password", username: "bob", password: "password of no registered user"},
		{name: "impossible username", username: "alice smith", password: "correct horse"},
		{name: "password over bcrypt limit", username: "alice", password: "correct horse" + strings.Repeat("!", domain.MaxPasswordBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, issuer := newTestService(t)
			if _, err := s.Register(context.Background(), "alice", "correct horse"); err != nil {
				t.Fatal(err)
			}
			token, err := s.Login(context.Background(), tc.username, tc.password)
			if !errors.Is(err, domain.ErrInvalidCredentials) || token != (Token{}) {
				t.Errorf("Login = %+v, %v; want ErrInvalidCredentials and no token", token, err)
			}
			if len(issuer.issued) != 0 {
				t.Errorf("tokens issued: %+v, want none", issuer.issued)
			}
		})
	}
}

func TestLoginRequiresUsernameAndPassword(t *testing.T) {
	s, _, _ := newTestService(t)
	for _, tc := range []struct{ username, password string }{{"", "password1"}, {"  ", "password1"}, {"alice", ""}} {
		if _, err := s.Login(context.Background(), tc.username, tc.password); !errors.Is(err, domain.ErrInvalidInput) {
			t.Errorf("Login(%q, %q) error = %v, want ErrInvalidInput", tc.username, tc.password, err)
		}
	}
}

func TestLoginDoesNotDisguiseFailuresAsBadCredentials(t *testing.T) {
	t.Run("storage", func(t *testing.T) {
		s, users, _ := newTestService(t)
		storageErr := errors.New("connection reset")
		users.failErr = storageErr
		_, err := s.Login(context.Background(), "alice", "password1")
		if !errors.Is(err, storageErr) || errors.Is(err, domain.ErrInvalidCredentials) {
			t.Errorf("Login error = %v, want the storage failure", err)
		}
	})
	t.Run("corrupted hash", func(t *testing.T) {
		s, users, _ := newTestService(t)
		users.users = []domain.User{{ID: 1, Username: "alice", PasswordHash: []byte("not a bcrypt hash")}}
		if _, err := s.Login(context.Background(), "alice", "password1"); err == nil || errors.Is(err, domain.ErrInvalidCredentials) {
			t.Errorf("Login error = %v, want an internal failure", err)
		}
	})
	t.Run("token signing", func(t *testing.T) {
		s, _, issuer := newTestService(t)
		if _, err := s.Register(context.Background(), "alice", "password1"); err != nil {
			t.Fatal(err)
		}
		signErr := errors.New("signer unavailable")
		issuer.failErr = signErr
		if _, err := s.Login(context.Background(), "alice", "password1"); !errors.Is(err, signErr) {
			t.Errorf("Login error = %v, want the signing failure", err)
		}
	})
}

func TestNewRejectsInvalidBcryptCost(t *testing.T) {
	for _, cost := range []int{bcrypt.MinCost - 1, bcrypt.MaxCost + 1} {
		if s, err := New(&memoryUsers{}, &recordingIssuer{}, cost); err == nil || s != nil {
			t.Errorf("cost %d: service=%v, err=%v; want an error", cost, s, err)
		}
	}
}
