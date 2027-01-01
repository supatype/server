package oauthserver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthorizeTakesS256Only(t *testing.T) {
	const challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	s := &Server{}
	require.NoError(t, s.validatePKCEParams("S256", challenge))
	require.NoError(t, s.validatePKCEParams("s256", challenge))
	for _, method := range []string{"plain", "PLAIN", "S512"} {
		require.ErrorContains(t, s.validatePKCEParams(method, challenge), "code_challenge_method must be 'S256'", method)
	}
}
