// Package tokenaud is the one audience rule shared by every place that accepts a project user's
// token: the auth API, the gateway and Studio. PostgREST applies the same rule through jwt-aud.
//
// A token issued for one resource (the project MCP, RFC 8707) names only that resource, so it is
// refused everywhere that expects the project's user audience
// (Decision-MCP-Token-Passthrough-2026-11-28, step zero).
package tokenaud

import (
	"slices"

	jwt "github.com/golang-jwt/jwt/v5"

	"github.com/supatype/server/internal/jwtsecret"
)

// Default is the user audience when SUPATYPE_JWT_AUD is not set, the same default the auth
// service applies when it issues tokens.
const Default = "authenticated"

// Want is the audience a deployment accepts: the configured one, or Default when it is empty.
func Want(configured string) string {
	if configured == "" {
		return Default
	}
	return configured
}

// Accepts reports whether a token whose aud claim is aud may be used where want is the accepted
// audience. A token with no audience is accepted, as PostgREST's jwt-aud accepts it: the project's
// API keys carry none. An empty string counts as no audience, because Cloud stored users with an
// empty one before SUPATYPE_JWT_AUD was set there.
func Accepts(aud []string, want string) bool {
	if !slices.ContainsFunc(aud, func(a string) bool { return a != "" }) {
		return true
	}
	return slices.Contains(aud, want)
}

// AcceptsClaims is Accepts for a claim set. An aud claim that is neither a string nor a list of
// strings is not accepted, as PostgREST refuses it.
func AcceptsClaims(claims map[string]any, want string) bool {
	aud, ok := audienceOf(claims["aud"])
	return ok && Accepts(aud, want)
}

// audienceOf reads an aud claim as JSON decoding left it. ok is false for any other shape.
func audienceOf(v any) ([]string, bool) {
	switch aud := v.(type) {
	case nil:
		return nil, true
	case string:
		return []string{aud}, true
	case []string:
		return aud, true
	case []any:
		out := make([]string, 0, len(aud))
		for _, item := range aud {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

// Foreign reports whether token is a JWT whose audience is not accepted where want is. The
// signature is not checked, so the answer may only ever be used to refuse: a value that is not a
// JWT at all is not foreign.
func Foreign(token, want string) bool {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		return false
	}
	return !AcceptsClaims(claims, want)
}

// SignedWith reports whether token carries a valid HS256 signature under any secret in secrets (the current one, or the previous while its rotation window is open). Its claims are
// not checked: an expired token is still one the project issued. An empty secret signs nothing.
func SignedWith(token string, secrets jwtsecret.Set) bool {
	p := jwt.NewParser(jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithoutClaimsValidation())
	return secrets.Try(func(secret string) error {
		_, err := p.Parse(token, func(*jwt.Token) (any, error) { return []byte(secret), nil })
		return err
	}) == nil
}
