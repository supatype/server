package auth

import (
	"net/http"

	mail "github.com/supatype/server/internal/auth/mailer"
	"github.com/supatype/server/internal/auth/models"
)

// The one-time token fields are not part of the user's JSON, so the receiver has
// to take them from the hashes in the payload or its links carry no token.
func (ts *MailRulesTestSuite) TestInboundHookLinksCarryTheirToken() {
	last, done := ts.useInboundHook()
	defer done()
	ts.createUser(teamAddress, true)

	code, body := ts.post("/recover", map[string]any{"email": teamAddress})
	ts.Require().Equal(http.StatusOK, code, body)
	ts.Require().Len(ts.Mails.RecoveryMailCalls, 1)
	ts.NotEmpty(last.EmailData.TokenHash)
	ts.Equal(last.EmailData.TokenHash, ts.Mails.RecoveryMailCalls[0].User.RecoveryToken)

	ts.Config.External.Email.AuthorizedAddresses = nil
	code, body = ts.post("/signup", map[string]any{"email": "new-e@example.com", "password": "password123"})
	ts.Require().Equal(http.StatusOK, code, body)
	ts.Require().Len(ts.Mails.ConfirmationMailCalls, 1)
	ts.Equal(last.EmailData.TokenHash, ts.Mails.ConfirmationMailCalls[0].User.ConfirmationToken)
}

func (ts *MailRulesTestSuite) TestInboundHookRestoresEachToken() {
	data := mail.EmailData{TokenHash: "hash-one", TokenHashNew: "hash-two"}
	for action, want := range map[string]models.User{
		mail.InviteVerification:    {ConfirmationToken: "hash-one"},
		mail.MagicLinkVerification: {RecoveryToken: "hash-one"},
		mail.EmailChangeVerification: {
			EmailChangeTokenNew:     "hash-one",
			EmailChangeTokenCurrent: "hash-two",
		},
		mail.ReauthenticationVerification: {},
	} {
		data.EmailActionType = action
		got := models.User{}
		applyTokenHashes(&got, data)
		ts.Equal(want, got, action)
	}
}
