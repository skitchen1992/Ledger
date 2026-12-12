package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	authv1 "github.com/skitchen1992/Ledger/gateway/auth/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// protectedEndpoints are every application endpoint: each needs a token.
var protectedEndpoints = []struct{ method, path, body string }{
	{http.MethodGet, "/api/transactions", ""},
	{http.MethodPost, "/api/transactions", `{"amount":1,"category":"еда"}`},
	{http.MethodGet, "/api/budgets", ""},
	{http.MethodPost, "/api/budgets", `{"category":"еда","limit":10}`},
	{http.MethodPost, "/api/transactions/bulk", `[{"amount":1,"category":"еда"}]`},
	{http.MethodGet, "/api/reports/summary?from=2026-11-01&to=2026-11-30", ""},
	{http.MethodGet, "/api/transactions/export.csv", ""},
	// Unknown application paths do not reveal whether they exist.
	{http.MethodGet, "/api/unknown", ""},
}

// serveWithAuthorization sends a request with the given Authorization header
// (none when empty) and checks the status and JSON content type.
func serveWithAuthorization(t *testing.T, handler http.Handler, method, path, body, authorization string, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != status {
		t.Fatalf("%s %s status = %d, want %d: %s", method, path, response.Code, status, response.Body.String())
	}
	assertContentType(t, response)
	return response
}

func TestProtectedEndpointsRequireBearerToken(t *testing.T) {
	for _, endpoint := range protectedEndpoints {
		for _, authorization := range []string{"", "Basic YWxpY2U6c2VjcmV0", "Bearer", "Bearer   ", "Token abc"} {
			t.Run(endpoint.method+" "+endpoint.path+" "+authorization, func(t *testing.T) {
				fake := &fakeLedger{}
				response := serveWithAuthorization(t, newGateway(t, fake), endpoint.method, endpoint.path, endpoint.body,
					authorization, http.StatusUnauthorized)
				assertJSONError(t, response, "missing bearer token")
				if got := response.Header().Get("WWW-Authenticate"); got != `Bearer realm="ledger"` {
					t.Errorf("WWW-Authenticate = %q, want the Bearer challenge", got)
				}
				assertNoCalls(t, fake)
			})
		}
	}
}

func TestInvalidTokensAreRejectedBeforeCallingLedger(t *testing.T) {
	withClaims := func(change func(jwt.MapClaims)) jwt.MapClaims {
		claims := testClaims()
		change(claims)
		return claims
	}
	hs256 := func(t *testing.T, claims jwt.MapClaims) string {
		return signToken(t, jwt.SigningMethodHS256, testJWTSecret, claims)
	}
	for _, tc := range []struct {
		name    string
		token   func(t *testing.T) string
		message string
		reason  string
	}{
		{name: "not a JWT", token: func(*testing.T) string { return "not-a-token" }, message: "invalid token", reason: "token is malformed"},
		{name: "foreign secret", token: func(t *testing.T) string {
			return signToken(t, jwt.SigningMethodHS256, []byte("another-secret-with-at-least-32-bytes"), testClaims())
		}, message: "invalid token", reason: "signature is invalid"},
		{name: "alg none", token: func(t *testing.T) string {
			return signToken(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, testClaims())
		}, message: "invalid token", reason: "signing method none is invalid"},
		{name: "HS512 with the same secret", token: func(t *testing.T) string {
			return signToken(t, jwt.SigningMethodHS512, testJWTSecret, testClaims())
		}, message: "invalid token", reason: "signing method HS512 is invalid"},
		{name: "expired", token: func(t *testing.T) string {
			return hs256(t, withClaims(func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Minute).Unix() }))
		}, message: "token expired", reason: "token is expired"},
		{name: "without exp", token: func(t *testing.T) string {
			return hs256(t, withClaims(func(c jwt.MapClaims) { delete(c, "exp") }))
		}, message: "invalid token", reason: "exp claim is required"},
		{name: "not valid yet", token: func(t *testing.T) string {
			return hs256(t, withClaims(func(c jwt.MapClaims) { c["nbf"] = time.Now().Add(time.Hour).Unix() }))
		}, message: "invalid token", reason: "token is not valid yet"},
		{name: "foreign issuer", token: func(t *testing.T) string {
			return hs256(t, withClaims(func(c jwt.MapClaims) { c["iss"] = "someone-else" }))
		}, message: "invalid token", reason: "token has invalid issuer"},
		{name: "without subject", token: func(t *testing.T) string {
			return hs256(t, withClaims(func(c jwt.MapClaims) { delete(c, "sub") }))
		}, message: "invalid token", reason: errNoSubject.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := captureLog(t)
			fake := &fakeLedger{}
			token := tc.token(t)
			response := serveWithAuthorization(t, newGateway(t, fake), http.MethodGet, "/api/transactions", "",
				"Bearer "+token, http.StatusUnauthorized)
			assertJSONError(t, response, tc.message)
			if got := response.Header().Get("WWW-Authenticate"); got != `Bearer realm="ledger", error="invalid_token"` {
				t.Errorf("WWW-Authenticate = %q, want invalid_token", got)
			}
			assertNoCalls(t, fake)
			if got := output.String(); !strings.Contains(got, tc.reason) || strings.Contains(got, token) {
				t.Errorf("log = %q, want the reason %q without the token", got, tc.reason)
			}
		})
	}
}

func TestValidTokenReachesLedger(t *testing.T) {
	token := signToken(t, jwt.SigningMethodHS256, testJWTSecret, testClaims())
	// The scheme is case-insensitive (RFC 7235); surrounding spaces are ignored.
	for _, authorization := range []string{"Bearer " + token, "bearer " + token, "BEARER  " + token + " "} {
		t.Run(authorization[:7], func(t *testing.T) {
			fake := &fakeLedger{}
			serveWithAuthorization(t, newGateway(t, fake), http.MethodGet, "/api/budgets", "", authorization, http.StatusOK)
			onlyCall(t, fake, "ListBudgets")
		})
	}
}

func TestPublicEndpointsDoNotRequireToken(t *testing.T) {
	auth := &fakeAuth{respond: func(_ context.Context, method string, _ proto.Message) (proto.Message, error) {
		if method == "Register" {
			return &authv1.RegisterResponse{UserId: 1, Username: "alice"}, nil
		}
		return &authv1.LoginResponse{AccessToken: "token", TokenType: "Bearer", ExpiresIn: 60}, nil
	}}
	handler := newHandler(t, startLedger(t, &fakeLedger{}).conn, startAuth(t, auth).conn, DefaultRequestTimeout)
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodGet, "/ping", "", http.StatusOK},
		{http.MethodGet, "/ready", "", http.StatusOK},
		{http.MethodPost, "/api/auth/register", `{"username":"alice","password":"password1"}`, http.StatusCreated},
		{http.MethodPost, "/api/auth/login", `{"username":"alice","password":"password1"}`, http.StatusOK},
		{http.MethodGet, "/api/auth/unknown", "", http.StatusNotFound},
		{http.MethodGet, "/unknown", "", http.StatusNotFound},
	} {
		t.Run(tc.path, func(t *testing.T) {
			serveWithAuthorization(t, handler, tc.method, tc.path, tc.body, "", tc.status)
		})
	}
}

func TestRegisterTranslatesBetweenJSONAndGRPC(t *testing.T) {
	auth := &fakeAuth{respond: func(context.Context, string, proto.Message) (proto.Message, error) {
		return &authv1.RegisterResponse{UserId: 42, Username: "alice@example.com"}, nil
	}}
	handler := newHandler(t, nil, startAuth(t, auth).conn, DefaultRequestTimeout)
	response := serveWithAuthorization(t, handler, http.MethodPost, "/api/auth/register",
		`{"username":" Alice@Example.com","password":"correct horse"}`, "", http.StatusCreated)
	if got := response.Body.String(); got != `{"id":42,"username":"alice@example.com"}`+"\n" {
		t.Errorf("register body = %s", got)
	}
	call := onlyCall(t, auth, "Register")
	// Gateway forwards the input unchanged: normalization is Auth's rule.
	want := &authv1.RegisterRequest{Username: " Alice@Example.com", Password: "correct horse"}
	if !proto.Equal(call.request, want) {
		t.Errorf("Register request = %v, want %v", call.request, want)
	}
	if !call.hasDeadline {
		t.Error("Register call has no deadline, want REQUEST_TIMEOUT")
	}
}

func TestLoginTranslatesBetweenJSONAndGRPC(t *testing.T) {
	auth := &fakeAuth{respond: func(context.Context, string, proto.Message) (proto.Message, error) {
		return &authv1.LoginResponse{AccessToken: "header.payload.signature", TokenType: "Bearer", ExpiresIn: 86400}, nil
	}}
	handler := newHandler(t, nil, startAuth(t, auth).conn, DefaultRequestTimeout)
	response := serveWithAuthorization(t, handler, http.MethodPost, "/api/auth/login",
		`{"username":"alice","password":"correct horse"}`, "", http.StatusOK)
	want := `{"access_token":"header.payload.signature","token_type":"Bearer","expires_in":86400}` + "\n"
	if got := response.Body.String(); got != want {
		t.Errorf("login body = %s, want %s", got, want)
	}
	call := onlyCall(t, auth, "Login")
	if wantRequest := (&authv1.LoginRequest{Username: "alice", Password: "correct horse"}); !proto.Equal(call.request, wantRequest) {
		t.Errorf("Login request = %v, want %v", call.request, wantRequest)
	}
}

// Auth calls map gRPC codes: InvalidArgument → 400, AlreadyExists → 409,
// Unauthenticated → 401, DeadlineExceeded/Canceled → 504, others → 500.
func TestAuthStatusesMapToHTTP(t *testing.T) {
	output := captureLog(t)
	for _, tc := range []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{name: "InvalidArgument", err: status.Error(codes.InvalidArgument, "invalid input: password must be 8 to 72 bytes long"),
			status: http.StatusBadRequest, message: "invalid input: password must be 8 to 72 bytes long"},
		{name: "AlreadyExists", err: status.Error(codes.AlreadyExists, "user already exists"), status: http.StatusConflict, message: "user already exists"},
		{name: "Unauthenticated", err: status.Error(codes.Unauthenticated, "invalid username or password"),
			status: http.StatusUnauthorized, message: "invalid username or password"},
		{name: "DeadlineExceeded", err: status.Error(codes.DeadlineExceeded, "context deadline exceeded"), status: http.StatusGatewayTimeout, message: timeoutMessage},
		{name: "Canceled", err: status.Error(codes.Canceled, "context canceled"), status: http.StatusGatewayTimeout, message: timeoutMessage},
		{name: "Internal", err: status.Error(codes.Internal, "internal server error"), status: http.StatusInternalServerError, message: "internal server error"},
		{name: "Unavailable", err: status.Error(codes.Unavailable, "dial auth: refused"), status: http.StatusInternalServerError, message: "internal server error"},
		{name: "Unknown", err: errors.New("unexpected failure"), status: http.StatusInternalServerError, message: "internal server error"},
	} {
		auth := &fakeAuth{respond: func(context.Context, string, proto.Message) (proto.Message, error) { return nil, tc.err }}
		handler := newHandler(t, nil, startAuth(t, auth).conn, DefaultRequestTimeout)
		for _, path := range []string{"/api/auth/register", "/api/auth/login"} {
			t.Run(tc.name+" "+path, func(t *testing.T) {
				output.Reset()
				response := serveWithAuthorization(t, handler, http.MethodPost, path,
					`{"username":"alice","password":"password1"}`, "", tc.status)
				assertJSONError(t, response, tc.message)
				if tc.status == http.StatusInternalServerError && !strings.Contains(output.String(), tc.err.Error()) {
					t.Errorf("log = %q, want the hidden Auth error", output.String())
				}
			})
		}
	}
}

func TestAuthInvalidJSONIsRejectedBeforeCallingAuth(t *testing.T) {
	for _, path := range []string{"/api/auth/register", "/api/auth/login"} {
		for _, tc := range []struct{ name, body string }{
			{name: "empty body", body: ""},
			{name: "invalid JSON", body: `{!`},
			{name: "array root", body: `[{"username":"alice"}]`},
			{name: "number password", body: `{"username":"alice","password":12345678}`},
			{name: "second document", body: `{"username":"alice","password":"password1"} {}`},
		} {
			t.Run(path+" "+tc.name, func(t *testing.T) {
				auth := &fakeAuth{}
				handler := newHandler(t, nil, startAuth(t, auth).conn, DefaultRequestTimeout)
				response := serveWithAuthorization(t, handler, http.MethodPost, path, tc.body, "", http.StatusBadRequest)
				if got := decodeResponse[map[string]string](t, response)["error"]; !strings.HasPrefix(got, "invalid JSON: ") {
					t.Errorf("error = %q, want invalid JSON description", got)
				}
				assertNoCalls(t, auth)
			})
		}
	}
}

func TestAuthRoutesAcceptOnlyPost(t *testing.T) {
	handler := newTestHandler(t)
	for _, path := range []string{"/api/auth/register", "/api/auth/login"} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			t.Run(method+" "+path, func(t *testing.T) {
				response := serveWithAuthorization(t, handler, method, path, "", "", http.StatusMethodNotAllowed)
				if got := response.Header().Get("Allow"); got != http.MethodPost {
					t.Errorf("Allow = %q, want POST", got)
				}
			})
		}
	}
}

func TestAuthCallTimesOutWithRequestDeadline(t *testing.T) {
	auth := &fakeAuth{respond: func(ctx context.Context, _ string, _ proto.Message) (proto.Message, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	const timeout = 50 * time.Millisecond
	handler := newHandler(t, nil, startAuth(t, auth).conn, timeout)
	response := serveWithAuthorization(t, handler, http.MethodPost, "/api/auth/login",
		`{"username":"alice","password":"password1"}`, "", http.StatusGatewayTimeout)
	assertJSONError(t, response, timeoutMessage)
	if call := onlyCall(t, auth, "Login"); !call.hasDeadline || call.deadline.Sub(call.received) > timeout {
		t.Errorf("Login deadline = %v (set=%t), want at most %s", call.deadline.Sub(call.received), call.hasDeadline, timeout)
	}
}

func TestNewHandlerRejectsShortJWTSecret(t *testing.T) {
	for _, secret := range [][]byte{nil, []byte(strings.Repeat("s", MinJWTSecretBytes-1))} {
		handler, err := NewHandler(Config{JWTSecret: secret, RequestTimeout: time.Second})
		if err == nil || handler != nil {
			t.Errorf("secret of %d bytes: handler=%v, err=%v; want an error", len(secret), handler, err)
		}
	}
}
