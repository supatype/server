package auth

import (
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
)

// A deleted account has no way to sign in, its passkeys included.
func (ts *PasskeyTestSuite) TestPasskeySignInRefusedAfterSoftDelete() {
	va := ts.registerPasskey()
	claims := &AccessTokenClaims{Role: "supatype_admin"}
	admin, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(ts.Config.JWT.Secret))
	require.NoError(ts.T(), err)

	w := ts.makeAuthenticatedRequest(http.MethodDelete, "http://localhost/admin/users/"+ts.TestUser.ID.String(), admin,
		map[string]any{"should_soft_delete": true})
	ts.Require().Equal(http.StatusOK, w.Code)

	creds, err := models.FindWebAuthnCredentialsByUserID(ts.API.db, ts.TestUser.ID)
	require.NoError(ts.T(), err)
	ts.Empty(creds)
	w, _ = ts.signInWithPasskey(va, "")
	ts.NotEqual(http.StatusOK, w.Code)
}

// An account deleted while its passkeys were kept is refused as well.
func (ts *PasskeyTestSuite) TestPasskeySignInRefusedForDeletedAccount() {
	va := ts.registerPasskey()
	require.NoError(ts.T(), ts.API.db.RawQuery(
		"UPDATE "+ts.TestUser.TableName()+" SET deleted_at = ? WHERE id = ?", time.Now(), ts.TestUser.ID).Exec())

	w, _ := ts.signInWithPasskey(va, "")
	ts.Equal(http.StatusBadRequest, w.Code)
}

func (ts *PasskeyTestSuite) addVerifiedFactor() {
	factor := models.NewTOTPFactor(ts.TestUser, "app")
	require.NoError(ts.T(), ts.API.db.Create(factor))
	require.NoError(ts.T(), factor.UpdateStatus(ts.API.db, models.FactorStateVerified))
}

// A passkey is added only from a session as strong as the account can give.
func (ts *PasskeyTestSuite) TestPasskeyRegistrationNeedsAAL2WithVerifiedFactor() {
	token := ts.generateToken(ts.TestUser, &ts.TestSession.ID)
	ts.addVerifiedFactor()

	for _, path := range []string{"options", "verify"} {
		w := ts.makeAuthenticatedRequest(http.MethodPost, "http://localhost/passkeys/registration/"+path, token, map[string]any{})
		ts.Equal(http.StatusForbidden, w.Code, path)
		ts.Equal("insufficient_aal", errorCodeOf(ts.T(), w), path)
	}

	require.NoError(ts.T(), ts.API.db.RawQuery(
		"UPDATE "+ts.TestSession.TableName()+" SET aal = 'aal2' WHERE id = ?", ts.TestSession.ID).Exec())
	ts.registerPasskey()
}
