package auth

import (
	"fmt"
	"net/http"
	"time"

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

// A request for a sign-in code that is refused changes nothing, so the sign-up
// still waiting to be confirmed keeps its password.
func (ts *ConfirmationTestSuite) TestRefusedSignInCodeKeepsPendingPassword() {
	refusals := map[string]struct {
		status int
		apply  func()
	}{
		"asked again too soon": {http.StatusTooManyRequests, func() {
			ts.Config.SMTP.MaxFrequency, ts.Config.Sms.MaxFrequency = time.Minute, time.Minute
		}},
		"sign-ups turned off": {http.StatusUnprocessableEntity, func() { ts.Config.DisableSignup = true }},
	}
	for name, refusal := range refusals {
		for field, value := range map[string]string{"email": pendingEmail, "phone": pendingPhone} {
			for _, autoconfirm := range []bool{false, true} {
				ts.Run(fmt.Sprintf("%s/%s/autoconfirm=%v", name, field, autoconfirm), func() {
					ts.SetupTest()
					ts.ok("/signup", map[string]interface{}{field: value, "password": signupPassword})
					before := ts.onlyUser()
					refusal.apply()
					ts.Config.Mailer.Autoconfirm, ts.Config.Sms.Autoconfirm = autoconfirm, autoconfirm
					code, out := ts.post("/otp", map[string]interface{}{field: value})
					ts.Equal(refusal.status, code, "%v", out)
					ts.Equal(before.EncryptedPassword, ts.onlyUser().EncryptedPassword)
				})
			}
		}
	}
}

// Two sign-ups that name different passwords may be two people, and the one who
// confirms need not be the first. Neither password works until whoever holds the
// email or phone sets one.
func (ts *ConfirmationTestSuite) TestSignupWithOtherPasswordDropsPendingPassword() {
	for _, c := range []struct {
		again string
		kept  bool
	}{{signupPassword, true}, {"another-password-1", false}} {
		for _, field := range []string{"email", "phone"} {
			ts.Run(fmt.Sprintf("%s kept=%v", field, c.kept), func() {
				ts.SetupTest()
				ts.Equal(c.kept, ts.signUpTwice(field, c.again))
			})
		}
	}
}

// signUpTwice signs up with signupPassword and then with again, confirms the
// account, and reports whether signupPassword signs in. The second password must
// work only when it is the same one.
func (ts *ConfirmationTestSuite) signUpTwice(field, again string) bool {
	value := map[string]string{"email": pendingEmail, "phone": pendingPhone}[field]
	for _, password := range []string{signupPassword, again} {
		ts.ok("/signup", map[string]interface{}{field: value, "password": password})
	}
	if field == "email" {
		ts.mail(ts.byEmail(pendingEmail), models.ConfirmationToken, pendingEmail)
		ts.verifyEmail("signup")
	} else {
		ts.ok("/verify", map[string]interface{}{"type": "sms", "phone": pendingPhone, "token": confirmationOTP})
	}
	first := ts.passwordSignIn(field, value)
	second, _ := ts.post("/token?grant_type=password", map[string]interface{}{field: value, "password": again})
	ts.Equal(first, second)
	return first == http.StatusOK
}

// A confirmation sent again with no password named changes nothing.
func (ts *ConfirmationTestSuite) TestResendKeepsPendingPassword() {
	ts.signUp()
	before := ts.byEmail(pendingEmail).EncryptedPassword
	ts.ok("/resend", map[string]interface{}{"type": "signup", "email": pendingEmail})
	ts.Equal(before, ts.byEmail(pendingEmail).EncryptedPassword)
}

// The rule holds for a second sign-up that comes too soon for another send: the
// confirmation already sent still opens the account.
func (ts *ConfirmationTestSuite) TestSignupTooSoonDropsOtherPendingPassword() {
	for field, value := range map[string]string{"email": pendingEmail, "phone": pendingPhone} {
		ts.SetupTest()
		ts.Config.SMTP.MaxFrequency, ts.Config.Sms.MaxFrequency = time.Minute, time.Minute
		ts.ok("/signup", map[string]interface{}{field: value, "password": signupPassword})
		first := ts.onlyUser()
		again := func(password string) *models.User {
			code, out := ts.post("/signup", map[string]interface{}{field: value, "password": password})
			ts.Equal(http.StatusTooManyRequests, code, "%v", out)
			return ts.onlyUser()
		}
		ts.Equal(first.EncryptedPassword, again(signupPassword).EncryptedPassword, field)
		after := again("another-password-1")
		ts.False(after.HasPassword(), field)
		ts.Equal(first.ConfirmationToken, after.ConfirmationToken, field)
	}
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
