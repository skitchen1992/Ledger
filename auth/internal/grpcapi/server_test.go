package grpcapi

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	authv1 "github.com/skitchen1992/Ledger/auth/auth/v1"
	"github.com/skitchen1992/Ledger/auth/domain"
	"github.com/skitchen1992/Ledger/auth/internal/token"
	"github.com/skitchen1992/Ledger/auth/service"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// memoryUsers is an in-memory repository; failErr makes every call fail and
// block makes calls wait for the context, like a stuck query.
type memoryUsers struct {
	mu      sync.Mutex
	users   map[string]domain.User
	failErr error
	block   bool
}

func (m *memoryUsers) Create(ctx context.Context, username string, passwordHash []byte) (domain.User, error) {
	if err := m.wait(ctx); err != nil {
		return domain.User{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, taken := m.users[username]; taken {
		return domain.User{}, domain.ErrUserExists
	}
	user := domain.User{ID: int64(len(m.users) + 1), Username: username, PasswordHash: passwordHash}
	m.users[username] = user
	return user, nil
}

func (m *memoryUsers) FindByUsername(ctx context.Context, username string) (domain.User, bool, error) {
	if err := m.wait(ctx); err != nil {
		return domain.User{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	user, found := m.users[username]
	return user, found, nil
}

func (m *memoryUsers) wait(ctx context.Context) error {
	m.mu.Lock()
	failErr, block := m.failErr, m.block
	m.mu.Unlock()
	if block {
		<-ctx.Done()
		return errors.New("driver: query interrupted")
	}
	return failErr
}

var testSecret = []byte("grpcapi-test-secret-32-bytes-min")

// startAuth serves the real service over bufconn with the logging interceptor.
func startAuth(t *testing.T) (authv1.AuthServiceClient, *memoryUsers) {
	t.Helper()
	users := &memoryUsers{users: make(map[string]domain.User)}
	issuer, err := token.NewIssuer(testSecret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := service.New(users, issuer, bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(LoggingInterceptor))
	authv1.RegisterAuthServiceServer(server, NewServer(authService))
	go server.Serve(listener)
	conn, err := grpc.NewClient("passthrough:///auth",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
		server.Stop()
	})
	return authv1.NewAuthServiceClient(conn), users
}

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	output := &lockedBuffer{}
	previous := log.Writer()
	log.SetOutput(output)
	t.Cleanup(func() { log.SetOutput(previous) })
	return output
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func assertStatus(t *testing.T, err error, code codes.Code, message string) {
	t.Helper()
	got := status.Convert(err)
	if got.Code() != code || got.Message() != message {
		t.Errorf("status = %s %q, want %s %q", got.Code(), got.Message(), code, message)
	}
}

func TestRegisterThenLoginIssuesVerifiableToken(t *testing.T) {
	output := captureLog(t)
	client, _ := startAuth(t)
	registered, err := client.Register(context.Background(), &authv1.RegisterRequest{Username: " Alice", Password: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	if registered.GetUserId() != 1 || registered.GetUsername() != "alice" {
		t.Errorf("Register = %v, want user 1 named alice", registered)
	}
	login, err := client.Login(context.Background(), &authv1.LoginRequest{Username: "ALICE", Password: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	if login.GetTokenType() != "Bearer" || login.GetExpiresIn() != int64(time.Hour/time.Second) {
		t.Errorf("Login = type %q, expires_in %d; want Bearer and 3600", login.GetTokenType(), login.GetExpiresIn())
	}
	claims := &jwt.RegisteredClaims{}
	if _, err := jwt.ParseWithClaims(login.GetAccessToken(), claims, func(*jwt.Token) (any, error) { return testSecret, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("ledger-auth"), jwt.WithExpirationRequired()); err != nil {
		t.Fatalf("access token does not verify: %v", err)
	}
	if claims.Subject != "1" {
		t.Errorf("sub = %q, want the registered user ID", claims.Subject)
	}
	logs := output.String()
	for _, want := range []string{"method=/auth.v1.AuthService/Register code=OK", "method=/auth.v1.AuthService/Login code=OK"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log = %q, want %q", logs, want)
		}
	}
	if strings.Contains(logs, "correct horse") || strings.Contains(logs, login.GetAccessToken()) {
		t.Errorf("log = %q leaks the password or the token", logs)
	}
}

func TestErrorsMapToGRPCCodes(t *testing.T) {
	client, _ := startAuth(t)
	if _, err := client.Register(context.Background(), &authv1.RegisterRequest{Username: "alice", Password: "password1"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		call    func() error
		code    codes.Code
		message string
	}{
		{name: "invalid username", call: func() error {
			_, err := client.Register(context.Background(), &authv1.RegisterRequest{Username: "a b", Password: "password1"})
			return err
		}, code: codes.InvalidArgument, message: "invalid input: username may contain only letters, digits and . _ - @ +"},
		{name: "short password", call: func() error {
			_, err := client.Register(context.Background(), &authv1.RegisterRequest{Username: "bob", Password: "short"})
			return err
		}, code: codes.InvalidArgument, message: "invalid input: password must be 8 to 72 bytes long"},
		{name: "taken username", call: func() error {
			_, err := client.Register(context.Background(), &authv1.RegisterRequest{Username: "Alice", Password: "password2"})
			return err
		}, code: codes.AlreadyExists, message: "user already exists"},
		{name: "wrong password", call: func() error {
			_, err := client.Login(context.Background(), &authv1.LoginRequest{Username: "alice", Password: "password2"})
			return err
		}, code: codes.Unauthenticated, message: "invalid username or password"},
		{name: "unknown user", call: func() error {
			_, err := client.Login(context.Background(), &authv1.LoginRequest{Username: "bob", Password: "password1"})
			return err
		}, code: codes.Unauthenticated, message: "invalid username or password"},
		{name: "missing password", call: func() error {
			_, err := client.Login(context.Background(), &authv1.LoginRequest{Username: "alice"})
			return err
		}, code: codes.InvalidArgument, message: "invalid input: username and password are required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertStatus(t, tc.call(), tc.code, tc.message)
		})
	}
}

func TestStorageFailureIsInternalWithCauseOnlyInLog(t *testing.T) {
	output := captureLog(t)
	client, users := startAuth(t)
	users.failErr = errors.New("dial tcp: password=secret refused")
	_, err := client.Register(context.Background(), &authv1.RegisterRequest{Username: "alice", Password: "password1"})
	assertStatus(t, err, codes.Internal, "internal server error")
	_, err = client.Login(context.Background(), &authv1.LoginRequest{Username: "alice", Password: "password1"})
	assertStatus(t, err, codes.Internal, "internal server error")
	if got := output.String(); !strings.Contains(got, "Register: create user: dial tcp") || !strings.Contains(got, "Login: find user: dial tcp") {
		t.Errorf("log = %q, want both causes", got)
	}
}

func TestDeadlineReachesStorage(t *testing.T) {
	client, users := startAuth(t)
	users.block = true
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := client.Login(ctx, &authv1.LoginRequest{Username: "alice", Password: "password1"})
	if code := status.Code(err); code != codes.DeadlineExceeded {
		t.Errorf("code = %s, want DeadlineExceeded", code)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("Login took %s after the deadline", elapsed)
	}
}
