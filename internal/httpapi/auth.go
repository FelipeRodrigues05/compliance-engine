package httpapi

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

// Principal is the authenticated caller.
type Principal struct {
	// Subject is a client id (client-credentials token) or a user id (user token).
	Subject string
	// IsUser marks a token issued to an end user by the bank's /auth/login.
	IsUser bool
}

type principalKey struct{}

func principalFrom(ctx context.Context) Principal {
	p, _ := ctx.Value(principalKey{}).(Principal)
	return p
}

// authenticator accepts the bank's HS256 tokens: the bank still issues them, and both
// services share the signing secret until an API gateway validates tokens upstream.
type authenticator struct {
	secret   []byte
	analysts []string
}

func (a authenticator) parse(header string) (Principal, bool) {
	raw, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || raw == "" {
		return Principal{}, false
	}
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return a.secret, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired())
	if err != nil {
		return Principal{}, false
	}
	sub, err := claims.GetSubject()
	if err != nil || sub == "" {
		return Principal{}, false
	}
	kind, _ := claims["type"].(string)
	return Principal{Subject: sub, IsUser: kind == "user"}, true
}

func (a authenticator) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := a.parse(r.Header.Get("Authorization"))
		if !ok {
			writeError(w, r, http.StatusUnauthorized, "Unauthorized")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

// requireAnalyst admits only allow-listed OAuth clients (the back office). End users
// can never decide their own case, whatever their token says.
func (a authenticator) requireAnalyst(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := principalFrom(r.Context())
		if p.IsUser || !slices.Contains(a.analysts, p.Subject) {
			writeError(w, r, http.StatusForbidden, "Only compliance analysts can do this")
			return
		}
		next(w, r)
	}
}

// canSeeUser: a user token only reaches its own data; client tokens (the bank's apps)
// reach any user, as they did in the bank.
func canSeeUser(p Principal, userID int64) bool {
	return !p.IsUser || p.Subject == strconv.FormatInt(userID, 10)
}
