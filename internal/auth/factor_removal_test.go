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

// methodsOf is the session's sign-in methods as its tokens list them, and the level of a token from
// its next refresh.
func (r *sessionRig) methodsOf(s *models.Session) ([]string, string) {
	r.t.Helper()
	var current models.RefreshToken
	require.NoError(r.t, r.api.db.Where("session_id = ? AND revoked IS FALSE", s.ID).First(&current))
	claims := &AccessTokenClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(decodeToken(r.t, r.refresh(current.Token)).Token, claims)
	require.NoError(r.t, err)
	methods := []string{}
	for _, entry := range claims.AuthenticationMethodReference {
		methods = append(methods, entry.Method)
	}
	return methods, claims.AuthenticatorAssuranceLevel
}

// raiseAgain has a second factor raise a session that is at AAL2 already.
func (r *sessionRig) raiseAgain(u *models.User, s *models.Session, factorType string, method models.AuthenticationMethod) *models.Factor {
	r.t.Helper()
	factor := models.NewFactor(u, factorType+" again", factorType, models.FactorStateVerified)
	require.NoError(r.t, r.api.db.Create(factor))
	require.NoError(r.t, models.AddClaimToSession(r.api.db, s.ID, method))
	require.NoError(r.t, s.UpdateAALAndAssociatedFactor(r.api.db, models.AAL2, &factor.ID))
	return factor
}

// A session keeps AAL2 while the factor that raised it last stands. Once that one is removed, nothing
// else the session did before holds it there.
func TestASessionRaisedTwiceFollowsItsLastFactor(t *testing.T) {
	r := newSessionRig(t, nil)
	u := r.user("raised-twice@example.com")
	phone, session, _ := r.raisedSession(u, models.Phone, models.MFAPhone)
	last := r.raiseAgain(u, session, models.TOTP, models.TOTPSignIn)

	require.Equal(t, http.StatusOK, r.removeFactor(u, phone.ID).Code)
	methods, level := r.methodsOf(session)
	require.Equal(t, "aal2", level, "the last factor stands")
	require.ElementsMatch(t, []string{"password", "totp"}, methods)

	require.Equal(t, http.StatusOK, r.removeFactor(u, last.ID).Code)
	methods, level = r.methodsOf(session)
	require.Equal(t, "aal1", level)
	require.Equal(t, []string{"password"}, methods)
}

func TestRemovingTheLastFactorOfASessionLowersIt(t *testing.T) {
	r := newSessionRig(t, nil)
	u := r.user("last-factor@example.com")
	phone, session, _ := r.raisedSession(u, models.Phone, models.MFAPhone)
	last := r.raiseAgain(u, session, models.TOTP, models.TOTPSignIn)
	_, standing, _ := r.raisedSession(u, models.WebAuthn, models.MFAWebAuthn)
	_, others, _ := r.raisedSession(r.user("someone-else@example.com"), models.TOTP, models.TOTPSignIn)

	require.Equal(t, http.StatusOK, r.removeFactor(u, last.ID).Code)
	methods, level := r.methodsOf(session)
	require.Equal(t, "aal1", level)
	require.Equal(t, []string{"password"}, methods)
	for name, kept := range map[string]*models.Session{"another factor's session": standing, "another user's session": others} {
		_, level = r.methodsOf(kept)
		require.Equal(t, "aal2", level, name)
	}

	// The session names no factor now. A record left from before does not raise it again.
	require.NoError(t, models.AddClaimToSession(r.api.db, session.ID, models.MFAPhone))
	require.Equal(t, http.StatusOK, r.removeFactor(u, phone.ID).Code)
	_, level = r.methodsOf(session)
	require.Equal(t, "aal1", level)
}

// Two factors of one type write the same method, which stays for the one that stands.
func TestRemovingOneOfTwoFactorsOfAType(t *testing.T) {
	r := newSessionRig(t, nil)
	u := r.user("same-type@example.com")
	first, session, _ := r.raisedSession(u, models.TOTP, models.TOTPSignIn)
	r.raiseAgain(u, session, models.TOTP, models.TOTPSignIn)
	require.Equal(t, http.StatusOK, r.removeFactor(u, first.ID).Code)
	methods, level := r.methodsOf(session)
	require.Equal(t, "aal2", level)
	require.ElementsMatch(t, []string{"password", "totp"}, methods)
}
