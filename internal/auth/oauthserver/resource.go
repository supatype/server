package oauthserver

import (
	"fmt"
	"strings"

	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
)

// oAuth2ErrorInvalidTarget is the RFC 8707 error for a resource the server will not issue tokens for.
const oAuth2ErrorInvalidTarget = "invalid_target"

// oAuth2ErrorInvalidScope is the RFC 6749 error for a scope the server cannot grant.
const oAuth2ErrorInvalidScope = "invalid_scope"

// authorizeError is a refused authorize request that names the OAuth error code to redirect with.
type authorizeError struct {
	code    string
	message string
}

func (e *authorizeError) Error() string { return e.message }

// checkResourceAllowed refuses a resource that is not in the allow-list. An empty list allows any
// resource, so deployments that never configured one keep their behaviour.
func checkResourceAllowed(resource string, allowed []string) error {
	if resource == "" || len(allowed) == 0 {
		return nil
	}
	for _, a := range allowed {
		if strings.TrimSpace(a) == resource {
			return nil
		}
	}
	return &authorizeError{code: oAuth2ErrorInvalidTarget, message: fmt.Sprintf("resource %q is not allowed", resource)}
}

// checkResourceRequired refuses a request that names no resource, or names the user audience, on an
// instance with a resource policy. A token with no resource carries the user audience, which the
// gateway, auth API and PostgREST accept, so a client that could reach it would get a user token
// outside every scope the policy sets. Instances with no policy keep today's behaviour.
func checkResourceRequired(resource, userAud string, cfg *conf.OAuthServerConfiguration) error {
	if !cfg.HasResourcePolicy() {
		return nil
	}
	if resource == "" {
		return &authorizeError{code: oAuth2ErrorInvalidTarget, message: "resource is required: this server issues tokens only for an allowed resource"}
	}
	if resource == userAud {
		return &authorizeError{code: oAuth2ErrorInvalidTarget, message: fmt.Sprintf("resource %q is not allowed", resource)}
	}
	return nil
}

// checkResourcePKCE requires S256 when a resource is requested. A token bound to a resource is
// accepted by a third party server, so the code behind it must not be exchangeable by anyone who
// saw a plain challenge. Requests without a resource may still use plain.
func checkResourcePKCE(resource, codeChallengeMethod string) error {
	if resource == "" {
		return nil
	}
	if !strings.EqualFold(codeChallengeMethod, "s256") {
		return &authorizeError{code: oAuth2ErrorInvalidRequest, message: "code_challenge_method must be 'S256' when resource is requested"}
	}
	return nil
}

// checkOpenIDSigning refuses the openid scope when the project signs with a shared secret. An ID
// token needs an asymmetric key, so the request would otherwise succeed up to the consent screen and
// fail with a 500 at the token exchange. A signing key that cannot be read is refused the same way.
func checkOpenIDSigning(scope string, jwtConfig *conf.JWTConfiguration) error {
	if !models.HasScope(models.ParseScopeString(scope), models.ScopeOpenID) {
		return nil
	}
	shared, err := conf.SignsWithSharedSecret(jwtConfig)
	if err == nil && !shared {
		return nil
	}
	return &authorizeError{
		code:    oAuth2ErrorInvalidScope,
		message: "the openid scope is not available: this project signs tokens with a shared secret (HS256), and ID tokens need an asymmetric signing key",
	}
}
