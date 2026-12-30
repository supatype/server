package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	mail "github.com/supatype/server/internal/auth/mailer"
	"github.com/supatype/server/internal/auth/mailer/mockclient"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/ratelimit"
)

const (
	teamAddress    = "team@example.com"
	outsideAddress = "outside@example.com"
)

// MailRulesTestSuite covers the authorized address list on every send path.
type MailRulesTestSuite struct {
	suite.Suite
	API    *API
	Config *conf.GlobalConfiguration
	Mails  *mockclient.MockMailer
}

func TestMailRules(t *testing.T) {
	mails := &mockclient.MockMailer{}
	api, config, err := setupAPIForTest(WithMailer(mails))
	require.NoError(t, err)
	defer api.db.Close()

	suite.Run(t, &MailRulesTestSuite{API: api, Config: config, Mails: mails})
}

func (ts *MailRulesTestSuite) SetupTest() {
	require.NoError(ts.T(), models.TruncateAll(ts.API.db))
	*ts.Mails = mockclient.MockMailer{}
	ts.Config.External.Email.AuthorizedAddresses = []string{teamAddress}
	ts.Config.Mailer.Autoconfirm = false
	ts.Config.Mailer.SecureEmailChangeEnabled = true
	ts.Config.DisableSignup = false
	ts.Config.Hook.SendEmail = conf.ExtensibilityPointConfiguration{}
	ts.limitEmails(1000)
}

func (ts *MailRulesTestSuite) limitEmails(events float64) {
	rate := conf.Rate{Events: events, OverTime: time.Hour}
	ts.Config.RateLimitEmailSent = rate
	ts.API.limiterOpts.Email = ratelimit.New(rate)
}

func (ts *MailRulesTestSuite) createUser(email string, confirmed bool) *models.User {
	u, err := models.NewUser("", email, "password123", ts.Config.JWT.Aud, nil)
	require.NoError(ts.T(), err)
	require.NoError(ts.T(), ts.API.db.Create(u))
	if confirmed {
		require.NoError(ts.T(), u.Confirm(ts.API.db))
	}
	return u
}

func (ts *MailRulesTestSuite) userExists(email string) bool {
	_, err := models.FindUserByEmailAndAudience(ts.API.db, email, ts.Config.JWT.Aud)
	if models.IsNotFoundError(err) {
		return false
	}
	require.NoError(ts.T(), err)
	return true
}

func (ts *MailRulesTestSuite) post(path string, body map[string]any) (int, string) {
	var buf bytes.Buffer
	require.NoError(ts.T(), json.NewEncoder(&buf).Encode(body))
	req := httptest.NewRequest(http.MethodPost, "http://localhost"+path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	ts.API.handler.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func (ts *MailRulesTestSuite) sent() int {
	m := ts.Mails
	return len(m.ConfirmationMailCalls) + len(m.RecoveryMailCalls) + len(m.MagicLinkMailCalls) +
		len(m.EmailChangeMailCalls) + len(m.EmailChangedMailCalls) + len(m.PasswordChangedMailCalls) +
		len(m.InviteMailCalls)
}

func hookInput(email, newEmail string, data mail.EmailData) *v0hooks.SendEmailInput {
	u := &models.User{Email: storage.NullString(email), EmailChange: newEmail}
	data.SiteURL = "http://localhost:9999"
	return &v0hooks.SendEmailInput{User: u, EmailData: data}
}

func (ts *MailRulesTestSuite) deliver(in *v0hooks.SendEmailInput) error {
	req := httptest.NewRequest(http.MethodPost, "http://localhost/internal/v0hooks/send-email", nil)
	return ts.API.DeliverInboundSendEmailHook(req, in)
}

func (ts *MailRulesTestSuite) TestInboundHookRefusesAddressesOutsideTheList() {
	cases := map[string]*v0hooks.SendEmailInput{
		"email": hookInput(outsideAddress, "", mail.EmailData{EmailActionType: mail.RecoveryVerification}),
		"new email": hookInput(teamAddress, outsideAddress,
			mail.EmailData{EmailActionType: mail.EmailChangeVerification}),
		"current email of a change": hookInput(outsideAddress, teamAddress,
			mail.EmailData{EmailActionType: mail.EmailChangeVerification}),
		"old email": hookInput(teamAddress, "",
			mail.EmailData{EmailActionType: mail.EmailChangedNotification, OldEmail: outsideAddress}),
	}
	for name, in := range cases {
		ts.Run(name, func() {
			err := ts.deliver(in)
			ts.Require().Error(err)
			ts.Contains(err.Error(), "not authorized")
			ts.Zero(ts.sent())
		})
	}
}

func (ts *MailRulesTestSuite) TestInboundHookTakesFromTheEmailLimit() {
	ts.limitEmails(1)
	in := hookInput(teamAddress, "", mail.EmailData{EmailActionType: mail.RecoveryVerification, Token: "123456"})

	ts.Require().NoError(ts.deliver(in))
	err := ts.deliver(in)

	ts.Require().Error(err)
	ts.Contains(err.Error(), "rate limit")
	ts.Equal(1, ts.sent())
}

// useInboundHook points the send-email hook at a server that hands the payload
// straight back to the built-in receiver, as the default configuration does.
func (ts *MailRulesTestSuite) useInboundHook() (*v0hooks.SendEmailInput, func()) {
	last := &v0hooks.SendEmailInput{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in v0hooks.SendEmailInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		*last = in
		if err := ts.API.DeliverInboundSendEmailHook(r, &in); err != nil {
			ts.T().Logf("inbound delivery failed: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	ts.Config.Hook.SendEmail = conf.ExtensibilityPointConfiguration{Enabled: true, URI: srv.URL}
	ts.Require().NoError(ts.Config.Hook.SendEmail.PopulateExtensibilityPoint())
	return last, srv.Close
}

func (ts *MailRulesTestSuite) TestSendThroughInboundHookIsCountedOnce() {
	last, done := ts.useInboundHook()
	defer done()
	ts.limitEmails(2)
	ts.createUser(teamAddress, true)

	code, body := ts.post("/recover", map[string]any{"email": teamAddress})
	ts.Require().Equal(http.StatusOK, code, body)
	ts.Equal(1, ts.sent())

	// One of the two is left: a replay of the same payload is counted, and the next one refused.
	ts.Require().NoError(ts.deliver(last))
	ts.Require().Error(ts.deliver(last))
	ts.Equal(2, ts.sent())
}

func (ts *MailRulesTestSuite) TestEmailChangedNotificationChecksTheOldAddress() {
	req := httptest.NewRequest(http.MethodPost, "http://localhost/verify", nil)
	req = req.WithContext(withExternalHost(req.Context(), mustParseURL(ts, "http://localhost:9999")))
	u := ts.createUser(teamAddress, true)

	err := ts.API.sendEmailChangedNotification(req, ts.API.db, u, outsideAddress)
	ts.Require().Error(err)
	ts.Zero(ts.sent())

	// The message goes to the old address only, so the new one does not decide it.
	outsider := ts.createUser(outsideAddress, true)
	ts.Require().NoError(ts.API.sendEmailChangedNotification(req, ts.API.db, outsider, teamAddress))
	ts.Equal(1, ts.sent())
}

// same asserts that an account and an unknown address get one answer.
func (ts *MailRulesTestSuite) same(path string, body map[string]any, known string, wantCode int) {
	body["email"] = known
	knownCode, knownBody := ts.post(path, body)
	body["email"] = "nobody-here@example.com"
	unknownCode, unknownBody := ts.post(path, body)

	ts.Equal(wantCode, knownCode, knownBody)
	ts.Equal(unknownCode, knownCode, "status differs: %s / %s", knownBody, unknownBody)
	ts.Equal(comparable(unknownBody, "nobody-here@example.com"), comparable(knownBody, known))
	ts.False(ts.userExists("nobody-here@example.com"), "a row was left behind")
	ts.Zero(ts.sent())
}

func (ts *MailRulesTestSuite) TestRecoverAnswersTheSame() {
	ts.createUser(outsideAddress, true)
	ts.same("/recover", map[string]any{}, outsideAddress, http.StatusOK)
}

func (ts *MailRulesTestSuite) TestMagicLinkAndOtpAnswerTheSame() {
	for _, autoconfirm := range []bool{true, false} {
		for name, tc := range map[string]struct {
			path string
			body map[string]any
		}{
			"magiclink":          {"/magiclink", map[string]any{}},
			"otp":                {"/otp", map[string]any{}},
			"otp without create": {"/otp", map[string]any{"create_user": false}},
		} {
			ts.Run(name, func() {
				ts.SetupTest()
				ts.Config.Mailer.Autoconfirm = autoconfirm
				ts.createUser(outsideAddress, true)
				ts.same(tc.path, tc.body, outsideAddress, http.StatusBadRequest)
			})
		}
	}
}

func (ts *MailRulesTestSuite) TestResendAnswersTheSame() {
	ts.createUser(outsideAddress, false)
	ts.same("/resend", map[string]any{"type": mail.SignupVerification}, outsideAddress, http.StatusOK)

	changing := ts.createUser(teamAddress, true)
	changing.EmailChange = "elsewhere@example.com"
	ts.Require().NoError(ts.API.db.UpdateOnly(changing, "email_change"))
	ts.same("/resend", map[string]any{"type": mail.EmailChangeVerification}, teamAddress, http.StatusOK)
}

func (ts *MailRulesTestSuite) TestSignupAnswersTheSameAndLeavesNoRow() {
	ts.createUser(outsideAddress, true)
	ts.same("/signup", map[string]any{"password": "password123"}, outsideAddress, http.StatusBadRequest)
}

func (ts *MailRulesTestSuite) TestAutoconfirmSignupSendsNothingAndStillWorks() {
	ts.Config.Mailer.Autoconfirm = true
	code, body := ts.post("/signup", map[string]any{"email": outsideAddress, "password": "password123"})
	ts.Equal(http.StatusOK, code, body)
	ts.True(ts.userExists(outsideAddress))
	ts.Zero(ts.sent())
}

func (ts *MailRulesTestSuite) TestInviteLeavesNoRow() {
	token := mailRulesAdminToken(ts)
	var buf bytes.Buffer
	ts.Require().NoError(json.NewEncoder(&buf).Encode(map[string]any{"email": outsideAddress}))
	req := httptest.NewRequest(http.MethodPost, "http://localhost/invite", &buf)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	ts.API.handler.ServeHTTP(w, req)

	ts.Equal(http.StatusBadRequest, w.Code, w.Body.String())
	ts.False(ts.userExists(outsideAddress))
	ts.Zero(ts.sent())
}

func (ts *MailRulesTestSuite) TestEmptyListSendsAsBefore() {
	ts.Config.External.Email.AuthorizedAddresses = nil
	ts.createUser(outsideAddress, true)
	ts.createUser("unconfirmed@example.com", false)

	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{"/recover", map[string]any{"email": outsideAddress}},
		{"/magiclink", map[string]any{"email": "new-a@example.com"}},
		{"/otp", map[string]any{"email": "new-b@example.com"}},
		{"/signup", map[string]any{"email": "new-c@example.com", "password": "password123"}},
		{"/resend", map[string]any{"email": "unconfirmed@example.com", "type": mail.SignupVerification}},
	} {
		before := ts.sent()
		code, body := ts.post(tc.path, tc.body)
		ts.Equal(http.StatusOK, code, "%s: %s", tc.path, body)
		ts.Equal(before+1, ts.sent(), tc.path)
	}
	in := hookInput("anyone@else.example", "", mail.EmailData{EmailActionType: mail.RecoveryVerification})
	ts.NoError(ts.deliver(in))

	ts.Config.Mailer.Autoconfirm = true
	code, body := ts.post("/magiclink", map[string]any{"email": "new-d@example.com"})
	ts.Equal(http.StatusOK, code, body)
	ts.True(ts.userExists("new-d@example.com"))
}

// comparable drops the per-request id, and the address the caller sent, so that
// the answers for two addresses can be compared.
func comparable(body, address string) string {
	body = strings.ReplaceAll(body, address, "ADDRESS")
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		return body
	}
	delete(m, "error_id")
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return string(out)
}

func mustParseURL(ts *MailRulesTestSuite, raw string) *url.URL {
	u, err := url.Parse(raw)
	ts.Require().NoError(err)
	return u
}

func mailRulesAdminToken(ts *MailRulesTestSuite) string {
	claims := &AccessTokenClaims{Role: "supatype_admin"}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(ts.Config.JWT.Secret))
	ts.Require().NoError(err)
	return token
}
