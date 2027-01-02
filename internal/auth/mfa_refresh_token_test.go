package auth

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
)

// verifyTOTP enrols a factor with the access token and verifies it, through the handlers.
func (r *sessionRig) verifyTOTP(accessToken string) *AccessTokenResponse {
	r.t.Helper()
	w := r.do(http.MethodPost, "/factors", accessToken, map[string]any{"factor_type": "totp", "issuer": "example.com"})
	require.Equal(r.t, http.StatusOK, w.Code, w.Body.String())
	enrolled := EnrollFactorResponse{}
	require.NoError(r.t, json.Unmarshal(w.Body.Bytes(), &enrolled))
	factorPath := "/factors/" + enrolled.ID.String()
	w = r.do(http.MethodPost, factorPath+"/challenge", accessToken, nil)
	require.Equal(r.t, http.StatusOK, w.Code, w.Body.String())
	challenge := ChallengeFactorResponse{}
	require.NoError(r.t, json.Unmarshal(w.Body.Bytes(), &challenge))
	code, err := totp.GenerateCode(enrolled.TOTP.Secret, time.Now().UTC())
	require.NoError(r.t, err)
	return decodeToken(r.t, r.do(http.MethodPost, factorPath+"/verify", accessToken, map[string]any{"challenge_id": challenge.ID, "code": code}))
}

func TestMFAReplacesEveryEarlierRefreshToken(t *testing.T) {
	r := newSessionRig(t, func(c *conf.GlobalConfiguration) {
		c.Security.RefreshTokenAlgorithmVersion = 0
		c.Security.RefreshTokenRotationEnabled = true
		c.Security.RefreshTokenReuseInterval = 30
		c.MFA.TOTP.EnrollEnabled, c.MFA.TOTP.VerifyEnabled = true, true
	})
	u := r.user("mfa@example.com")
	first, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	second := decodeToken(t, r.refresh(first.RefreshToken))

	upgraded := r.verifyTOTP(second.Token)

	for name, old := range map[string]string{"the live token": second.RefreshToken, "the one before": first.RefreshToken} {
		w := r.refresh(old)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", name, w.Body.String())
	}
	next := decodeToken(t, r.refresh(upgraded.RefreshToken))
	claims := &AccessTokenClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(next.Token, claims)
	require.NoError(t, err)
	require.Equal(t, "aal2", claims.AuthenticatorAssuranceLevel)
	decodeToken(t, r.refresh(next.RefreshToken))
}
