package auth

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/models"
)

// requireRepeatedSignup checks a sign-up answer for an address that already has
// an account: no session, nothing of the account, and the account unchanged.
func (ts *ConfirmationTestSuite) requireRepeatedSignup(before *models.User, body map[string]interface{}) {
	autoconfirm := ts.Config.Mailer.Autoconfirm || ts.Config.Sms.Autoconfirm
	code, out := ts.post("/signup", body)
	if autoconfirm {
		ts.Equal(http.StatusUnprocessableEntity, code, "%v", out)
		ts.Equal("user_already_exists", out["error_code"])
	} else {
		ts.Equal(http.StatusOK, code, "%v", out)
		ts.NotEqual(before.ID.String(), out["id"])
		for _, key := range []string{"banned_until", "invited_at", "factors"} {
			ts.Nil(out[key], key)
		}
	}
	ts.Nil(out["access_token"])

	after, err := models.FindUserByID(ts.API.db, before.ID)
	ts.Require().NoError(err)
	ts.Equal(before.Identities, after.Identities)
	ts.Equal(before.EncryptedPassword, after.EncryptedPassword)
	ts.Equal(before.EmailConfirmedAt, after.EmailConfirmedAt)
	ts.Equal(before.PhoneConfirmedAt, after.PhoneConfirmedAt)
}

// existingWith makes an account with an email and a phone, one of them
// confirmed, and a provider identity sign-up has no reason to touch.
func (ts *ConfirmationTestSuite) existingWith(confirm ...func(*models.User)) *models.User {
	u := ts.newUser(pendingPhone, pendingEmail)
	for _, c := range confirm {
		c(u)
	}
	identity, err := models.NewIdentity(u, "google", map[string]interface{}{"sub": "google-sub"})
	ts.Require().NoError(err)
	ts.Require().NoError(ts.API.db.Create(identity))
	return ts.byEmail(pendingEmail)
}

func (ts *ConfirmationTestSuite) TestSignupForAccountWithOtherIdentifierConfirmed() {
	cases := map[string]struct {
		confirm func(*models.User)
		body    map[string]interface{}
	}{
		"email sign-up, phone confirmed": {
			func(u *models.User) { ts.Require().NoError(u.ConfirmPhone(ts.API.db)) },
			map[string]interface{}{"email": pendingEmail, "password": "another-password-1"},
		},
		"phone sign-up, email confirmed": {
			func(u *models.User) { ts.Require().NoError(u.Confirm(ts.API.db)) },
			map[string]interface{}{"phone": pendingPhone, "password": "another-password-1"},
		},
	}
	for name, c := range cases {
		for _, autoconfirm := range []bool{false, true} {
			ts.Run(name, func() {
				ts.SetupTest()
				ts.Config.Mailer.Autoconfirm, ts.Config.Sms.Autoconfirm = autoconfirm, autoconfirm
				before := ts.existingWith(c.confirm)
				ts.requireRepeatedSignup(before, c.body)
			})
		}
	}
}

// Auto-confirm is for new accounts. One that is waiting to be confirmed stays
// so, whether it came from an invite, an administrator or an earlier sign-up.
func (ts *ConfirmationTestSuite) TestAutoconfirmLeavesUnconfirmedAccountUnconfirmed() {
	email := map[string]interface{}{"email": pendingEmail, "password": "another-password-1"}
	phone := map[string]interface{}{"phone": pendingPhone, "password": "another-password-1"}
	cases := map[string]struct {
		create func()
		body   map[string]interface{}
	}{
		"invited": {func() {
			code, out := ts.admin(http.MethodPost, "/invite", map[string]interface{}{"email": pendingEmail})
			ts.Require().Equal(http.StatusOK, code, "%v", out)
		}, email},
		"earlier sign-up":      {ts.signUp, email},
		"earlier phone signup": {func() { ts.ok("/signup", map[string]interface{}{"phone": pendingPhone, "password": signupPassword}) }, phone},
	}
	for name, c := range cases {
		ts.Run(name, func() {
			ts.SetupTest()
			c.create()
			ts.Config.Mailer.Autoconfirm, ts.Config.Sms.Autoconfirm = true, true
			ts.requireRepeatedSignup(ts.onlyUser(), c.body)
		})
	}
}

// A repeated sign-up is answered with the same fields as a first one, all from
// the request. The empty identities list is the documented sign of an address
// that already has an account, so that one difference stays, and an account
// still waiting to be confirmed, which is sent its confirmation again, has the
// identity and the ID it will sign in with.
func (ts *ConfirmationTestSuite) TestRepeatedSignupAnswerMatchesFirst() {
	first := map[string]interface{}{"name": "First", "plan": "pro"}
	second := map[string]interface{}{"name": "Second"}
	for field, values := range map[string][2]string{
		"email": {pendingEmail, "other@example.com"},
		"phone": {pendingPhone, "447700900125"},
	} {
		for _, confirmed := range []bool{false, true} {
			ts.Run(fmt.Sprintf("%s confirmed=%v", field, confirmed), func() {
				ts.SetupTest()
				ts.Config.Sms.TestOTP["447700900125"] = confirmationOTP
				signUp := func(value string, data map[string]interface{}) map[string]interface{} {
					return ts.ok("/signup", map[string]interface{}{field: value, "password": signupPassword, "data": data})
				}
				account := signUp(values[0], first)["id"]
				if confirmed {
					u := ts.onlyUser()
					ts.Require().NoError(u.Confirm(ts.API.db))
				}
				repeated, fresh := signUp(values[0], second), signUp(values[1], second)

				ts.Equal(!confirmed, repeated["id"] == account)
				if confirmed {
					ts.Equal([]interface{}{}, repeated["identities"])
					delete(repeated, "identities")
					delete(fresh, "identities")
				}
				ts.Equal(withoutValues(fresh, values[1]), withoutValues(repeated, values[0]))
			})
		}
	}
}

// withoutValues is an answer with its IDs, times and the given address blanked,
// which is all that two answers to the same request may differ in.
func withoutValues(answer interface{}, address string) interface{} {
	switch v := answer.(type) {
	case map[string]interface{}:
		out := map[string]interface{}{}
		for key, value := range v {
			out[key] = withoutValues(value, address)
		}
		return out
	case []interface{}:
		out := []interface{}{}
		for _, value := range v {
			out = append(out, withoutValues(value, address))
		}
		return out
	case string:
		if _, err := uuid.FromString(v); err == nil || v == address {
			return "blank"
		}
		if _, err := time.Parse(time.RFC3339Nano, v); err == nil {
			return "time"
		}
	}
	return answer
}

// onlyUser is the one account the test made.
func (ts *ConfirmationTestSuite) onlyUser() *models.User {
	u := &models.User{}
	ts.Require().NoError(ts.API.db.Q().First(u))
	u, err := models.FindUserByID(ts.API.db, u.ID)
	ts.Require().NoError(err)
	return u
}

func (ts *ConfirmationTestSuite) TestAutoconfirmStillSignsInNewUsers() {
	ts.Config.Mailer.Autoconfirm, ts.Config.Sms.Autoconfirm = true, true
	for _, body := range []map[string]interface{}{
		{"email": pendingEmail, "password": signupPassword},
		{"phone": pendingPhone, "password": signupPassword},
	} {
		ts.NotNil(ts.ok("/signup", body)["access_token"])
	}
}

// A sign-in code asked for at the unconfirmed address of an account goes to it,
// whether or not sign-ups are auto-confirmed, and confirming it keeps the
// password of an account that already has a confirmed phone.
func (ts *ConfirmationTestSuite) TestSignInCodeForAccountWithConfirmedPhone() {
	for _, autoconfirm := range []bool{false, true} {
		ts.SetupTest()
		ts.Config.Mailer.Autoconfirm = autoconfirm
		ts.newUser(pendingPhone, pendingEmail, phoneConfirmed)
		ts.ok("/otp", map[string]interface{}{"email": pendingEmail})
		u := ts.byEmail(pendingEmail)
		ts.Require().NotEmpty(u.RecoveryToken)
		ts.mail(u, models.RecoveryToken, pendingEmail)
		ts.verifyEmail("magiclink")
		ts.Equal(http.StatusOK, ts.passwordSignIn("email", pendingEmail))
	}
}

func (ts *ConfirmationTestSuite) TestSignInCodeForAccountWithConfirmedEmail() {
	ts.newUser(pendingPhone, pendingEmail, emailConfirmed)
	ts.ok("/otp", map[string]interface{}{"phone": pendingPhone})
	ts.ok("/verify", map[string]interface{}{"type": "sms", "phone": pendingPhone, "token": confirmationOTP})
	ts.Equal(http.StatusOK, ts.passwordSignIn("phone", pendingPhone))
}
