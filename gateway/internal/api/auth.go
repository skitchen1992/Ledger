package api

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	authv1 "github.com/skitchen1992/Ledger/gateway/auth/v1"
	"google.golang.org/grpc/codes"
)

const (
	// MinJWTSecretBytes is the shortest accepted HS256 secret (256 bits); Auth
	// applies the same limit to the JWT_SECRET it signs tokens with.
	MinJWTSecretBytes = 32
	// tokenIssuer is the iss claim Auth puts into every access token.
	tokenIssuer = "ledger-auth"
)

// tokenVerifier checks access tokens issued by Auth: HS256 signature with the
// shared secret, iss, a required unexpired exp and a non-empty sub (user ID).
type tokenVerifier struct {
	secret []byte
	parser *jwt.Parser
}

func newTokenVerifier(secret []byte) *tokenVerifier {
	return &tokenVerifier{
		secret: secret,
		parser: jwt.NewParser(
			// Only HS256: "none" and algorithm confusion are rejected.
			jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
			jwt.WithIssuer(tokenIssuer),
			jwt.WithExpirationRequired(),
		),
	}
}

var errNoSubject = errors.New("token has no subject")

func (v *tokenVerifier) verify(raw string) error {
	claims := &jwt.RegisteredClaims{}
	if _, err := v.parser.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) {
		return v.secret, nil
	}); err != nil {
		return err
	}
	if claims.Subject == "" {
		return errNoSubject
	}
	return nil
}

// requiresToken reports whether a path is an application endpoint. /ping,
// /ready, registration and login stay public; unknown paths outside /api/ get
// their usual 404.
func requiresToken(path string) bool {
	return strings.HasPrefix(path, "/api/") && !strings.HasPrefix(path, "/api/auth/")
}

// authMiddleware rejects requests to application endpoints without a valid
// `Authorization: Bearer <token>` header with 401 before they reach Ledger.
func authMiddleware(next http.Handler, verifier *tokenVerifier) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requiresToken(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		scheme, raw, found := strings.Cut(r.Header.Get("Authorization"), " ")
		raw = strings.TrimSpace(raw)
		if !found || !strings.EqualFold(scheme, "Bearer") || raw == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ledger"`)
			writeError(w, r, http.StatusUnauthorized, "missing bearer token")
			return
		}
		if err := verifier.verify(raw); err != nil {
			// The reason is logged; the token itself is a credential and is not.
			log.Printf("reject token for %s %s: %v", r.Method, r.URL.Path, err)
			w.Header().Set("WWW-Authenticate", `Bearer realm="ledger", error="invalid_token"`)
			message := "invalid token"
			if errors.Is(err, jwt.ErrTokenExpired) {
				message = "token expired"
			}
			writeError(w, r, http.StatusUnauthorized, message)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *handler) register(w http.ResponseWriter, r *http.Request) {
	var request CredentialsRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	user, err := h.auth.Register(r.Context(), &authv1.RegisterRequest{Username: request.Username, Password: request.Password})
	if err != nil {
		writeGRPCError(w, r, err, authErrorResponse)
		return
	}
	writeJSON(w, r, http.StatusCreated, UserResponse{ID: user.GetUserId(), Username: user.GetUsername()})
}

func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	var request CredentialsRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	token, err := h.auth.Login(r.Context(), &authv1.LoginRequest{Username: request.Username, Password: request.Password})
	if err != nil {
		writeGRPCError(w, r, err, authErrorResponse)
		return
	}
	writeJSON(w, r, http.StatusOK, TokenResponse{
		AccessToken: token.GetAccessToken(), TokenType: token.GetTokenType(), ExpiresIn: token.GetExpiresIn(),
	})
}

// authErrorResponse maps a gRPC code of Auth to the public HTTP status and message.
func authErrorResponse(code codes.Code, message string) (int, string) {
	switch code {
	case codes.InvalidArgument:
		return http.StatusBadRequest, message
	case codes.AlreadyExists:
		return http.StatusConflict, "user already exists"
	case codes.Unauthenticated:
		return http.StatusUnauthorized, "invalid username or password"
	case codes.DeadlineExceeded, codes.Canceled:
		return http.StatusGatewayTimeout, timeoutMessage
	default:
		return http.StatusInternalServerError, "internal server error"
	}
}
