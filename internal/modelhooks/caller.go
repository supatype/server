package modelhooks

import (
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/jwtsecret"
)

// clockLeeway is how far PostgREST lets a token's times and its own clock disagree.
const clockLeeway = 30 * time.Second

// VerifiedClaims reads the claims of the request's bearer token as PostgREST will. A request with no
// token has none, and is not an error. An error is a token PostgREST refuses.
func VerifiedClaims(req *http.Request, secrets jwtsecret.Set) (jwt.MapClaims, error) {
	token := bearerToken(req)
	if token == "" {
		return nil, nil
	}
	claims := jwt.MapClaims{}
	err := secrets.Try(func(secret string) error {
		claims = jwt.MapClaims{}
		_, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return []byte(secret), nil },
			jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Name}), jwt.WithLeeway(clockLeeway))
		return err
	})
	return claims, err
}

// IsStudioWrite reports whether req is a write Studio's proxy forwards for a role that may change
// content, which Studio's own policies admit to every row.
func IsStudioWrite(req *http.Request) bool { return studioWrite(req) }
