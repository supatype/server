package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
)

// registerPasskey runs the existing registration ceremony for ts.TestUser and returns the
// authenticator holding the new credential.
func (ts *PasskeyTestSuite) registerPasskey() *virtualAuthenticator {
	token := ts.generateToken(ts.TestUser, &ts.TestSession.ID)

	w := ts.makeAuthenticatedRequest(http.MethodPost, "http://localhost/passkeys/registration/options", token, nil)
	ts.Require().Equal(http.StatusOK, w.Code)
	var optionsResp PasskeyRegistrationOptionsResponse
	require.NoError(ts.T(), json.NewDecoder(w.Body).Decode(&optionsResp))

	va := &virtualAuthenticator{
		rpID:   ts.Config.WebAuthn.RPID,
		origin: ts.Config.WebAuthn.RPOrigins[0],
	}
	credResp, err := va.createCredential(optionsResp.Options)
	require.NoError(ts.T(), err)

	w = ts.makeAuthenticatedRequest(http.MethodPost, "http://localhost/passkeys/registration/verify", token, map[string]any{
		"challenge_id":        optionsResp.ChallengeID,
		"credential_response": json.RawMessage(credResp.JSON),
	})
	ts.Require().Equal(http.StatusOK, w.Code)
	return va
}

func (ts *PasskeyTestSuite) startAuthentication(body any) *PasskeyAuthenticationOptionsResponse {
	w := ts.makeRequest(http.MethodPost, "http://localhost/passkeys/authentication/options", body)
	ts.Require().Equal(http.StatusOK, w.Code)
	var resp PasskeyAuthenticationOptionsResponse
	require.NoError(ts.T(), json.NewDecoder(w.Body).Decode(&resp))
	ts.Require().NotEmpty(resp.ChallengeID)
	ts.Require().NotNil(resp.Options)
	return &resp
}

func (ts *PasskeyTestSuite) verifyAuthentication(challengeID string, assertion *virtualAssertionResponse) *httptest.ResponseRecorder {
	return ts.makeRequest(http.MethodPost, "http://localhost/passkeys/authentication/verify", map[string]any{
		"challenge_id":        challengeID,
		"credential_response": json.RawMessage(assertion.JSON),
	})
}

func (ts *PasskeyTestSuite) signInWithPasskey(va *virtualAuthenticator, email string) (*httptest.ResponseRecorder, *AccessTokenResponse) {
	var optionsResp *PasskeyAuthenticationOptionsResponse
	if email == "" {
		optionsResp = ts.startAuthentication(nil)
	} else {
		optionsResp = ts.startAuthentication(map[string]any{"email": email})
	}
	assertion, err := va.getAssertion(optionsResp.Options, []byte(ts.TestUser.ID.String()))
	require.NoError(ts.T(), err)
	w := ts.verifyAuthentication(optionsResp.ChallengeID, assertion)
	if w.Code != http.StatusOK {
		return w, nil
	}
	var token AccessTokenResponse
	require.NoError(ts.T(), json.NewDecoder(w.Body).Decode(&token))
	return w, &token
}

func decodeJWTPayload(t *testing.T, accessToken string) map[string]any {
	t.Helper()
	parts := strings.Split(accessToken, ".")
	require.Len(t, parts, 3)
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims map[string]any
	require.NoError(t, json.Unmarshal(raw, &claims))
	return claims
}

func jwtAMRMethods(t *testing.T, claims map[string]any) []string {
	t.Helper()
	entries, ok := claims["amr"].([]any)
	require.True(t, ok)
	methods := make([]string, 0, len(entries))
	for _, entry := range entries {
		item, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if method, ok := item["method"].(string); ok {
			methods = append(methods, method)
		}
	}
	return methods
}

func errorCodeOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]any
	require.NoError(t, json.NewDecoder(w.Body).Decode(&body))
	code, _ := body["error_code"].(string)
	return code
}

// TestPasskeySignInDiscoverableHappyPath signs in with no email typed, using the account
// handle stored in the authenticator. It checks the session claims, the consumed challenge,
// the updated sign count and last-used timestamp.
func (ts *PasskeyTestSuite) TestPasskeySignInDiscoverableHappyPath() {
	va := ts.registerPasskey()

	optionsResp := ts.startAuthentication(nil)
	ts.Empty(optionsResp.Options.Response.AllowedCredentials, "discoverable sign-in must not list credentials")
	ts.NotZero(optionsResp.ExpiresAt)
	challengeID, err := uuid.FromString(optionsResp.ChallengeID)
	require.NoError(ts.T(), err)
	challenge, err := models.FindWebAuthnChallengeByID(ts.API.db, challengeID)
	require.NoError(ts.T(), err)
	ts.Equal(models.WebAuthnChallengeTypeAuthentication, challenge.ChallengeType)
	ts.Nil(challenge.UserID)

	// A discoverable assertion needs userHandle; without it the server must refuse.
	noHandle, err := va.getAssertion(optionsResp.Options, nil)
	require.NoError(ts.T(), err)
	w := ts.verifyAuthentication(optionsResp.ChallengeID, noHandle)
	ts.Equal(http.StatusBadRequest, w.Code)
	ts.Equal("webauthn_verification_failed", errorCodeOf(ts.T(), w))

	// Fresh sign count (2 after the refused attempt) succeeds.
	assertion, err := va.getAssertion(optionsResp.Options, []byte(ts.TestUser.ID.String()))
	require.NoError(ts.T(), err)
	w = ts.verifyAuthentication(optionsResp.ChallengeID, assertion)
	ts.Require().Equal(http.StatusOK, w.Code)

	var token AccessTokenResponse
	require.NoError(ts.T(), json.NewDecoder(w.Body).Decode(&token))
	ts.NotEmpty(token.Token)
	ts.NotEmpty(token.RefreshToken)
	ts.Require().NotNil(token.User)
	ts.Equal(ts.TestUser.ID, token.User.ID)

	claims := decodeJWTPayload(ts.T(), token.Token)
	ts.Equal("aal1", claims["aal"])
	ts.Contains(jwtAMRMethods(ts.T(), claims), "passkey")

	// Challenge was consumed.
	_, err = models.FindWebAuthnChallengeByID(ts.API.db, challengeID)
	ts.True(models.IsNotFoundError(err))

	// Sign count and last used were recorded.
	creds, err := models.FindWebAuthnCredentialsByUserID(ts.API.db, ts.TestUser.ID)
	require.NoError(ts.T(), err)
	ts.Require().Len(creds, 1)
	ts.Equal(uint32(2), creds[0].SignCount)
	ts.NotNil(creds[0].LastUsedAt)
}

// TestPasskeySignInEmailFirstHappyPath passes an email to get an allow list restricted to the
// account's passkeys, then signs in without a userHandle.
func (ts *PasskeyTestSuite) TestPasskeySignInEmailFirstHappyPath() {
	va := ts.registerPasskey()

	optionsResp := ts.startAuthentication(map[string]any{"email": "passkey@example.com"})
	ts.Require().Len(optionsResp.Options.Response.AllowedCredentials, 1)
	ts.Equal(va.credentialID, []byte(optionsResp.Options.Response.AllowedCredentials[0].CredentialID))
	challengeID, err := uuid.FromString(optionsResp.ChallengeID)
	require.NoError(ts.T(), err)
	challenge, err := models.FindWebAuthnChallengeByID(ts.API.db, challengeID)
	require.NoError(ts.T(), err)
	ts.Require().NotNil(challenge.UserID)
	ts.Equal(ts.TestUser.ID, *challenge.UserID)

	assertion, err := va.getAssertion(optionsResp.Options, nil)
	require.NoError(ts.T(), err)
	w := ts.verifyAuthentication(optionsResp.ChallengeID, assertion)
	ts.Require().Equal(http.StatusOK, w.Code)

	var token AccessTokenResponse
	require.NoError(ts.T(), json.NewDecoder(w.Body).Decode(&token))
	ts.Require().NotNil(token.User)
	ts.Equal(ts.TestUser.ID, token.User.ID)
	claims := decodeJWTPayload(ts.T(), token.Token)
	ts.Equal("aal1", claims["aal"])
	ts.Contains(jwtAMRMethods(ts.T(), claims), "passkey")
}

// TestPasskeySignInWrongOrigin refuses an assertion whose client data origin is not configured.
func (ts *PasskeyTestSuite) TestPasskeySignInWrongOrigin() {
	va := ts.registerPasskey()
	optionsResp := ts.startAuthentication(nil)
	va.origin = "https://evil.example"

	assertion, err := va.getAssertion(optionsResp.Options, []byte(ts.TestUser.ID.String()))
	require.NoError(ts.T(), err)
	w := ts.verifyAuthentication(optionsResp.ChallengeID, assertion)
	ts.Equal(http.StatusBadRequest, w.Code)
	ts.Equal("webauthn_verification_failed", errorCodeOf(ts.T(), w))

	creds, err := models.FindWebAuthnCredentialsByUserID(ts.API.db, ts.TestUser.ID)
	require.NoError(ts.T(), err)
	ts.Require().Len(creds, 1)
	ts.Equal(uint32(0), creds[0].SignCount, "refused assertion must not update the sign count")
}

// TestPasskeySignInWrongRPID refuses an assertion signed for a different relying party.
func (ts *PasskeyTestSuite) TestPasskeySignInWrongRPID() {
	va := ts.registerPasskey()
	optionsResp := ts.startAuthentication(nil)
	va.rpID = "evil.example"

	assertion, err := va.getAssertion(optionsResp.Options, []byte(ts.TestUser.ID.String()))
	require.NoError(ts.T(), err)
	w := ts.verifyAuthentication(optionsResp.ChallengeID, assertion)
	ts.Equal(http.StatusBadRequest, w.Code)
	ts.Equal("webauthn_verification_failed", errorCodeOf(ts.T(), w))
}

// TestPasskeySignInReplayedChallenge refuses to use a consumed challenge a second time.
func (ts *PasskeyTestSuite) TestPasskeySignInReplayedChallenge() {
	va := ts.registerPasskey()
	optionsResp := ts.startAuthentication(nil)
	assertion, err := va.getAssertion(optionsResp.Options, []byte(ts.TestUser.ID.String()))
	require.NoError(ts.T(), err)

	w := ts.verifyAuthentication(optionsResp.ChallengeID, assertion)
	ts.Require().Equal(http.StatusOK, w.Code)

	replay := ts.verifyAuthentication(optionsResp.ChallengeID, assertion)
	ts.Equal(http.StatusBadRequest, replay.Code)
	ts.Equal("webauthn_challenge_not_found", errorCodeOf(ts.T(), replay))
}

// TestPasskeySignInLowerSignCount refuses an assertion whose signature counter does not advance.
func (ts *PasskeyTestSuite) TestPasskeySignInLowerSignCount() {
	va := ts.registerPasskey()
	// Two successful sign-ins advance the stored counter to 2.
	for i := 0; i < 2; i++ {
		w, token := ts.signInWithPasskey(va, "")
		ts.Require().Equal(http.StatusOK, w.Code)
		ts.Require().NotNil(token)
	}
	creds, err := models.FindWebAuthnCredentialsByUserID(ts.API.db, ts.TestUser.ID)
	require.NoError(ts.T(), err)
	ts.Require().Len(creds, 1)
	ts.Require().Equal(uint32(2), creds[0].SignCount)

	// Next assertion carries counter 1, lower than the stored 2.
	va.signCount = 0
	optionsResp := ts.startAuthentication(nil)
	assertion, err := va.getAssertion(optionsResp.Options, []byte(ts.TestUser.ID.String()))
	require.NoError(ts.T(), err)
	w := ts.verifyAuthentication(optionsResp.ChallengeID, assertion)
	ts.Equal(http.StatusBadRequest, w.Code)
	ts.Equal("webauthn_verification_failed", errorCodeOf(ts.T(), w))

	creds, err = models.FindWebAuthnCredentialsByUserID(ts.API.db, ts.TestUser.ID)
	require.NoError(ts.T(), err)
	ts.Equal(uint32(2), creds[0].SignCount, "refused assertion must not change the stored sign count")
}

// TestPasskeySignInDoesNotSatisfyMFA keeps passkey sign-in at AAL1, like password sign-in,
// even when the account has a verified MFA factor.
func (ts *PasskeyTestSuite) TestPasskeySignInDoesNotSatisfyMFA() {
	va := ts.registerPasskey()
	factor := models.NewTOTPFactor(ts.TestUser, "authenticator")
	require.NoError(ts.T(), ts.API.db.Create(factor))
	require.NoError(ts.T(), factor.UpdateStatus(ts.API.db, models.FactorStateVerified))

	w := ts.makeRequest(http.MethodPost, "http://localhost/passkeys/authentication/options", nil)
	ts.Require().Equal(http.StatusOK, w.Code)
	var optionsResp PasskeyAuthenticationOptionsResponse
	require.NoError(ts.T(), json.NewDecoder(w.Body).Decode(&optionsResp))
	assertion, err := va.getAssertion(optionsResp.Options, []byte(ts.TestUser.ID.String()))
	require.NoError(ts.T(), err)
	w = ts.verifyAuthentication(optionsResp.ChallengeID, assertion)
	ts.Require().Equal(http.StatusOK, w.Code)

	var token AccessTokenResponse
	require.NoError(ts.T(), json.NewDecoder(w.Body).Decode(&token))
	claims := decodeJWTPayload(ts.T(), token.Token)
	ts.Equal("aal1", claims["aal"])
	methods := jwtAMRMethods(ts.T(), claims)
	ts.Contains(methods, "passkey")
	ts.NotContains(methods, "totp")
}

// TestPasskeySignInAccountRules applies the same banned and unconfirmed rules as password sign-in.
func (ts *PasskeyTestSuite) TestPasskeySignInAccountRules() {
	va := ts.registerPasskey()

	ts.TestUser.EmailConfirmedAt = nil
	require.NoError(ts.T(), ts.API.db.Update(ts.TestUser))
	w, _ := ts.signInWithPasskey(va, "")
	ts.Equal(http.StatusBadRequest, w.Code)
	ts.Equal("email_not_confirmed", errorCodeOf(ts.T(), w))

	confirmedAt := time.Now()
	ts.TestUser.EmailConfirmedAt = &confirmedAt
	bannedUntil := time.Now().Add(time.Hour)
	ts.TestUser.BannedUntil = &bannedUntil
	require.NoError(ts.T(), ts.API.db.Update(ts.TestUser))
	w, _ = ts.signInWithPasskey(va, "")
	ts.Equal(http.StatusBadRequest, w.Code)
	ts.Equal("user_banned", errorCodeOf(ts.T(), w))
}

// TestPasskeySignInUnknownEmail refuses an email with no account without revealing whether it exists.
func (ts *PasskeyTestSuite) TestPasskeySignInUnknownEmail() {
	w := ts.makeRequest(http.MethodPost, "http://localhost/passkeys/authentication/options", map[string]any{
		"email": "nobody@example.com",
	})
	ts.Equal(http.StatusBadRequest, w.Code)
	ts.Equal("invalid_credentials", errorCodeOf(ts.T(), w))
}

// TestPasskeySignInDisabled respects the passkey feature gate.
func (ts *PasskeyTestSuite) TestPasskeySignInDisabled() {
	ts.Config.Passkey.Enabled = false
	w := ts.makeRequest(http.MethodPost, "http://localhost/passkeys/authentication/options", nil)
	ts.Equal(http.StatusNotFound, w.Code)
	ts.Equal("passkey_disabled", errorCodeOf(ts.T(), w))
}

// TestPasskeySignInRateLimit applies the same per-client sign-in limiter as the password token route.
func (ts *PasskeyTestSuite) TestPasskeySignInRateLimit() {
	limit := int(ts.Config.RateLimitTokenRefresh)
	ts.Require().Greater(limit, 0)
	for i := 0; i < limit; i++ {
		w := ts.makeRequestAsClient(http.MethodPost, "http://localhost/passkeys/authentication/options", nil, "203.0.113.200")
		ts.Require().Equal(http.StatusOK, w.Code)
	}
	w := ts.makeRequestAsClient(http.MethodPost, "http://localhost/passkeys/authentication/options", nil, "203.0.113.200")
	ts.Equal(http.StatusTooManyRequests, w.Code)
}

func (ts *PasskeyTestSuite) makeRequestAsClient(method, path string, body any, client string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		require.NoError(ts.T(), json.NewEncoder(&buf).Encode(body))
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if header := ts.Config.RateLimitHeader; header != "" {
		req.Header.Set(header, client)
	} else {
		req.RemoteAddr = client + ":1234"
	}
	ts.API.handler.ServeHTTP(w, req)
	return w
}
