package auth

import (
	"net/http"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/models"
)

// raisedSession is a session taken to AAL2 by a factor of the given type.
func (r *sessionRig) raisedSession(u *models.User, factorType string, method models.AuthenticationMethod) (*models.Factor, *models.Session, string) {
	r.t.Helper()
	factor := models.NewFactor(u, factorType, factorType, models.FactorStateVerified)
	require.NoError(r.t, r.api.db.Create(factor))
	token, session := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	require.NoError(r.t, models.AddClaimToSession(r.api.db, session.ID, method))
	require.NoError(r.t, session.UpdateAALAndAssociatedFactor(r.api.db, models.AAL2, &factor.ID))
	return factor, session, token.Token
}

func (r *sessionRig) levelOf(u *models.User, s *models.Session) (string, string) {
	r.t.Helper()
	session, err := models.FindSessionByID(r.api.db, s.ID, false)
	require.NoError(r.t, err)
	aal, _, err := session.CalculateAALAndAMR(r.reload(u))
	require.NoError(r.t, err)
	return session.GetAAL(), aal.String()
}

func TestRemovingAFactorLowersItsSessions(t *testing.T) {
	cases := map[string]models.AuthenticationMethod{
		models.TOTP:     models.TOTPSignIn,
		models.Phone:    models.MFAPhone,
		models.WebAuthn: models.MFAWebAuthn,
	}
	for factorType, method := range cases {
		for _, byAdmin := range []bool{false, true} {
			r := newSessionRig(t, nil)
			u := r.user("factor@example.com")
			factor, session, token := r.raisedSession(u, factorType, method)
			path := "/factors/" + factor.ID.String()
			if byAdmin {
				path = "/admin/users/" + u.ID.String() + path
				token = r.sign(jwt.MapClaims{"role": "service_role"})
			}
			w := r.do(http.MethodDelete, path, token, nil)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			stored, computed := r.levelOf(u, session)
			assert.Equal(t, "aal1", stored, "%s by admin %v", factorType, byAdmin)
			assert.Equal(t, "aal1", computed, "%s by admin %v", factorType, byAdmin)
		}
	}
}
