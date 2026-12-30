package auth

import (
	"net/http"
	"time"

	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	mail "github.com/supatype/server/internal/auth/mailer"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

// An account that was mailed a moment ago is answered as an unknown address is,
// not with the wait it would otherwise be told about.
func (ts *MailRulesTestSuite) TestResendSignupAnswersBeforeLookingTheAccountUp() {
	u := ts.createUser(outsideAddress, false)
	now := time.Now()
	u.ConfirmationSentAt = &now
	ts.Require().NoError(ts.API.db.UpdateOnly(u, "confirmation_sent_at"))

	ts.same("/resend", map[string]any{"type": mail.SignupVerification}, outsideAddress, http.StatusOK)
}

func (ts *MailRulesTestSuite) TestRecipientsMustBeOneWellFormedAddress() {
	ts.Config.External.Email.AuthorizedAddresses = []string{teamAddress, "kim@example.com"}
	for _, to := range []string{
		"team+ <victim@example.com",
		"team+x,victim@example.com",
		"team+x\r\nBcc: victim@example.com",
		"team@example.com\r\n",
		"\u212Aim@example.com", // the Kelvin sign, which folds to k
	} {
		u := &models.User{Email: storage.NullString(to)}
		err := ts.API.requireAuthorizedRecipients(u, sendEmailParams{emailActionType: mail.RecoveryVerification})
		ts.True(isEmailNotAuthorized(err), "%q was not refused: %v", to, err)
	}
	for _, to := range []string{teamAddress, "Team+ci@Example.com", "kim@example.com"} {
		u := &models.User{Email: storage.NullString(to)}
		ts.NoError(ts.API.requireAuthorizedRecipients(u, sendEmailParams{emailActionType: mail.RecoveryVerification}), to)
	}
}

func (ts *MailRulesTestSuite) TestListEntryWithALabelMatchesItself() {
	ts.Config.External.Email.AuthorizedAddresses = []string{"team+ci@example.com"}

	ts.NoError(ts.API.requireAuthorizedEmail("team+ci@example.com"))
	ts.NoError(ts.API.requireAuthorizedEmail("Team+CI@example.com"))
	ts.Error(ts.API.requireAuthorizedEmail("team+other@example.com"))
	ts.Error(ts.API.requireAuthorizedEmail(teamAddress))
}

func (ts *MailRulesTestSuite) TestPrepaidSendExpires() {
	var p prepaidSends
	start := time.Now()
	key := sendKey{1}

	p.add(key, start)
	ts.False(p.take(key, start.Add(prepaidSendTTL)))

	p.add(key, start)
	ts.True(p.take(key, start.Add(prepaidSendTTL-time.Second)))
	ts.False(p.take(key, start), "a credit is used once")
}

func (ts *MailRulesTestSuite) TestAddingACreditDropsTheExpiredOnesForThatKey() {
	var p prepaidSends
	start := time.Now()
	key := sendKey{1}

	p.add(key, start)
	p.add(key, start.Add(prepaidSendTTL/2))
	p.add(key, start.Add(prepaidSendTTL))

	ts.Len(p.expires[key], 2)
}

// A credit pays for one message only: the same recipient with other contents is
// another message.
func (ts *MailRulesTestSuite) TestPrepaidKeyCoversTheEmailData() {
	base := mail.EmailData{EmailActionType: mail.RecoveryVerification, Token: "123456", TokenHash: "h"}
	key := func(data mail.EmailData) sendKey {
		k, err := ts.API.hookSendKey(hookInput(teamAddress, "", data))
		ts.Require().NoError(err)
		return k
	}
	ts.Equal(key(base), key(base))

	for name, change := range map[string]func(*v0hooks.SendEmailInput){
		"code":     func(in *v0hooks.SendEmailInput) { in.EmailData.Token = "654321" },
		"hash":     func(in *v0hooks.SendEmailInput) { in.EmailData.TokenHash = "other" },
		"redirect": func(in *v0hooks.SendEmailInput) { in.EmailData.RedirectTo = "https://else.example" },
		"action":   func(in *v0hooks.SendEmailInput) { in.EmailData.EmailActionType = mail.MagicLinkVerification },
	} {
		in := hookInput(teamAddress, "", base)
		change(in)
		ts.NotEqual(key(base), key(in.EmailData), name)
	}
}
