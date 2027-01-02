package auth

import (
	"net/http"

	"github.com/supatype/server/internal/auth/models"
)

const replacementEmail = "replacement@example.com"

// linked gives u an identity of the given provider with that email.
func (ts *ConfirmationTestSuite) linked(u *models.User, providerName, email string, verified bool) *models.Identity {
	identity, err := models.NewIdentity(u, providerName, map[string]interface{}{
		"sub": providerName + "-" + u.ID.String(), "email": email, "email_verified": verified,
	})
	ts.Require().NoError(err)
	ts.Require().NoError(ts.API.db.Create(identity))
	return identity
}

func (ts *ConfirmationTestSuite) sessionFor(u *models.User) string {
	session, err := models.NewSession(u.ID, nil)
	ts.Require().NoError(err)
	ts.Require().NoError(ts.API.db.Create(session))
	out := ts.ok("/token?grant_type=password", map[string]interface{}{"email": u.GetEmail(), "password": signupPassword})
	return out["access_token"].(string)
}

// unlinkPrimary removes the identity that holds the account's email, which
// makes the other identity's email the account's.
func (ts *ConfirmationTestSuite) unlinkPrimary(verified bool) (hash string) {
	ts.Config.Security.ManualLinkingEnabled = true
	u := ts.newUser("", pendingEmail, emailConfirmed)
	primary := ts.linked(u, "email", pendingEmail, true)
	ts.linked(u, "google", replacementEmail, verified)
	token := ts.sessionFor(u)
	hash = ts.mail(ts.byEmail(pendingEmail), models.RecoveryToken, pendingEmail)

	code, out := ts.request(http.MethodDelete, "/user/identities/"+primary.ID.String(), token, nil)
	ts.Require().Equal(http.StatusOK, code, "%v", out)
	return hash
}

func (ts *ConfirmationTestSuite) requireLinkRefused(kind, hash string) {
	code, out := ts.post("/verify", map[string]interface{}{"type": kind, "token_hash": hash})
	ts.Equal(http.StatusForbidden, code, "%v", out)
	ts.Nil(out["access_token"])
}

func (ts *ConfirmationTestSuite) TestUnlinkStopsLinksSentToTheOldEmail() {
	hash := ts.unlinkPrimary(true)
	ts.requireLinkRefused("recovery", hash)
	ts.Empty(ts.byEmail(replacementEmail).RecoveryToken)
}

// The notice of an unlink goes to the address the account had before it.
func (ts *ConfirmationTestSuite) TestUnlinkNoticeGoesToThePreviousEmail() {
	ts.Config.Mailer.Notifications.IdentityUnlinkedEnabled = true
	ts.unlinkPrimary(true)
	ts.Require().Len(ts.Mailer.IdentityUnlinkedMailCalls, 1)
	ts.Equal(pendingEmail, ts.Mailer.IdentityUnlinkedMailCalls[0].User.GetEmail())
}

// Unlinking keeps the new email confirmed exactly when a sign-up with it would
// have been.
func (ts *ConfirmationTestSuite) TestUnlinkFollowsAutoconfirm() {
	for _, autoconfirm := range []bool{true, false} {
		ts.SetupTest()
		ts.Config.Mailer.Autoconfirm = autoconfirm
		ts.unlinkPrimary(false)
		ts.Equal(autoconfirm, ts.byEmail(replacementEmail).IsConfirmed(), "autoconfirm %v", autoconfirm)
	}
}

func (ts *ConfirmationTestSuite) adminUpdate(u *models.User, body map[string]interface{}) {
	code, out := ts.admin(http.MethodPut, "/admin/users/"+u.ID.String(), body)
	ts.Require().Equal(http.StatusOK, code, "%v", out)
}

func (ts *ConfirmationTestSuite) TestAdminEmailChangeStopsLinksSentToTheOldEmail() {
	u := ts.newUser("", pendingEmail, emailConfirmed)
	recovery := ts.mail(u, models.RecoveryToken, pendingEmail)
	confirmation := ts.mail(u, models.ConfirmationToken, pendingEmail)

	ts.adminUpdate(u, map[string]interface{}{"email": replacementEmail})

	ts.requireLinkRefused("recovery", recovery)
	ts.requireLinkRefused("signup", confirmation)
	after := ts.byEmail(replacementEmail)
	ts.Empty(after.RecoveryToken)
	ts.Empty(after.ConfirmationToken)
}

func (ts *ConfirmationTestSuite) TestAdminPhoneChangeStopsPendingCodes() {
	u := ts.newUser(pendingPhone, pendingEmail, emailConfirmed, phoneConfirmed)
	hash := ts.mail(u, models.ConfirmationToken, pendingPhone)
	ts.adminUpdate(u, map[string]interface{}{"phone": "447700900999"})
	ts.requireLinkRefused("signup", hash)
}

// Saving a user without changing how they are reached leaves a pending link.
func (ts *ConfirmationTestSuite) TestAdminUpdateWithSameContactKeepsPendingLink() {
	u := ts.newUser(pendingPhone, pendingEmail, emailConfirmed, phoneConfirmed)
	hash := ts.mail(u, models.RecoveryToken, pendingEmail)
	ts.adminUpdate(u, map[string]interface{}{"email": "Pending@Example.com", "phone": "+" + pendingPhone})
	ts.ok("/verify", map[string]interface{}{"type": "recovery", "token_hash": hash})
}
