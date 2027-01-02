package auth

import (
	"net/http"

	"github.com/supatype/server/internal/auth/models"
)

// A sign-up finished with its own confirmation code keeps its password.
func (ts *ConfirmationTestSuite) TestSignupConfirmationKeepsPassword() {
	for _, kind := range []string{"signup", "email"} {
		ts.SetupTest()
		ts.signUp()
		ts.mail(ts.byEmail(pendingEmail), models.ConfirmationToken, pendingEmail)
		ts.verifyEmail(kind)
		ts.Equal(http.StatusOK, ts.passwordSignIn("email", pendingEmail), kind)
	}
}

// An account confirmed after asking for a sign-in code drops the password that
// was set before the confirmation.
func (ts *ConfirmationTestSuite) TestSignInCodeConfirmationDropsEarlierPassword() {
	for _, path := range []string{"/otp", "/magiclink"} {
		for _, kind := range []string{"signup", "email"} {
			ts.SetupTest()
			ts.signUp()
			ts.ok(path, map[string]interface{}{"email": pendingEmail})
			ts.mail(ts.byEmail(pendingEmail), models.ConfirmationToken, pendingEmail)
			ts.verifyEmail(kind)
			ts.Equal(http.StatusBadRequest, ts.passwordSignIn("email", pendingEmail), "%s %s", path, kind)
		}
	}
}

func (ts *ConfirmationTestSuite) TestRecoveryConfirmationDropsEarlierPassword() {
	for _, kind := range []string{"recovery", "magiclink", "email"} {
		ts.SetupTest()
		ts.signUp()
		ts.ok("/recover", map[string]interface{}{"email": pendingEmail})
		ts.mail(ts.byEmail(pendingEmail), models.RecoveryToken, pendingEmail)
		ts.verifyEmail(kind)
		ts.Equal(http.StatusBadRequest, ts.passwordSignIn("email", pendingEmail), kind)
		u := ts.byEmail(pendingEmail)
		ts.True(u.IsConfirmed())
		ts.Require().Len(u.Identities, 1)
		ts.True(u.Identities[0].IsEmailVerified(), kind)
	}
}

func (ts *ConfirmationTestSuite) TestInviteAcceptanceDropsEarlierPassword() {
	invite := map[string]func() (int, map[string]interface{}){
		"invite": func() (int, map[string]interface{}) {
			return ts.admin(http.MethodPost, "/invite", map[string]interface{}{"email": pendingEmail})
		},
		"generate_link": func() (int, map[string]interface{}) {
			return ts.admin(http.MethodPost, "/admin/generate_link", map[string]interface{}{"type": "invite", "email": pendingEmail})
		},
	}
	for name, send := range invite {
		ts.SetupTest()
		ts.signUp()
		code, out := send()
		ts.Require().Equal(http.StatusOK, code, "%s: %v", name, out)
		ts.mail(ts.byEmail(pendingEmail), models.ConfirmationToken, pendingEmail)
		ts.verifyEmail("invite")
		ts.Equal(http.StatusBadRequest, ts.passwordSignIn("email", pendingEmail), name)
	}
}

// With auto-confirm on, a sign-in code still reaches an account that was left
// unconfirmed. Entering the code confirms it, and asking for one does not.
func (ts *ConfirmationTestSuite) TestAutoconfirmSignInCodeDropsEarlierPassword() {
	ts.signUp()
	ts.Config.Mailer.Autoconfirm = true
	ts.ok("/otp", map[string]interface{}{"email": pendingEmail})
	u := ts.byEmail(pendingEmail)
	ts.False(u.IsConfirmed())
	ts.Len(ts.Mailer.ConfirmationMailCalls, 2)
	ts.mail(u, models.ConfirmationToken, pendingEmail)
	ts.verifyEmail("email")
	ts.True(ts.byEmail(pendingEmail).IsConfirmed())
	ts.Equal(http.StatusBadRequest, ts.passwordSignIn("email", pendingEmail))
}

func (ts *ConfirmationTestSuite) TestAutoconfirmPhoneSignInCodeDropsEarlierPassword() {
	ts.ok("/signup", map[string]interface{}{"phone": pendingPhone, "password": signupPassword})
	ts.Config.Sms.Autoconfirm = true
	ts.ok("/otp", map[string]interface{}{"phone": pendingPhone})
	ts.False(ts.onlyUser().IsPhoneConfirmed())
	ts.ok("/verify", map[string]interface{}{"type": "sms", "phone": pendingPhone, "token": confirmationOTP})
	ts.Equal(http.StatusBadRequest, ts.passwordSignIn("phone", pendingPhone))
}

func (ts *ConfirmationTestSuite) TestPhoneSignupConfirmationKeepsPassword() {
	ts.ok("/signup", map[string]interface{}{"phone": pendingPhone, "password": signupPassword})
	ts.ok("/verify", map[string]interface{}{"type": "sms", "phone": pendingPhone, "token": confirmationOTP})
	ts.Equal(http.StatusOK, ts.passwordSignIn("phone", pendingPhone))
}

func (ts *ConfirmationTestSuite) TestPhoneSignInCodeConfirmationDropsEarlierPassword() {
	ts.ok("/signup", map[string]interface{}{"phone": pendingPhone, "password": signupPassword})
	ts.ok("/otp", map[string]interface{}{"phone": pendingPhone})
	ts.ok("/verify", map[string]interface{}{"type": "sms", "phone": pendingPhone, "token": confirmationOTP})
	ts.Equal(http.StatusBadRequest, ts.passwordSignIn("phone", pendingPhone))
}

// A password an administrator gave a confirmed account is kept.
func (ts *ConfirmationTestSuite) TestAdminCreatedPasswordIsKept() {
	code, out := ts.admin(http.MethodPost, "/admin/users", map[string]interface{}{
		"email": pendingEmail, "password": signupPassword, "email_confirm": true,
	})
	ts.Require().Equal(http.StatusOK, code, "%v", out)
	ts.ok("/otp", map[string]interface{}{"email": pendingEmail})
	ts.mail(ts.byEmail(pendingEmail), models.RecoveryToken, pendingEmail)
	ts.verifyEmail("magiclink")
	ts.Equal(http.StatusOK, ts.passwordSignIn("email", pendingEmail))
}
