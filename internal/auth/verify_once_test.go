package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"time"

	"github.com/supatype/server/internal/auth/crypto"
	mail "github.com/supatype/server/internal/auth/mailer"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/sms_provider"
	"github.com/supatype/server/internal/conf"
	"gopkg.in/h2non/gock.v1"
)

// A one-time code sent by email or text, and the link that carries it, sign in once however many
// requests use it at the same moment.
func (ts *VerifyTestSuite) TestOneTimeCodeUsedTwiceAtOnce() {
	const phone, email, otp = "12345678", "test@example.com", "123456"
	emailHash, phoneHash := crypto.GenerateTokenHash(email, otp), crypto.GenerateTokenHash(phone, otp)
	post := func(body map[string]string) func() *http.Request {
		return func() *http.Request {
			raw, err := json.Marshal(body)
			ts.Require().NoError(err)
			req := httptest.NewRequest(http.MethodPost, "http://localhost/verify", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			return req
		}
	}
	signup := func(u *models.User, now *time.Time) (string, models.OneTimeTokenType) {
		u.ConfirmationToken, u.ConfirmationSentAt = emailHash, now
		return emailHash, models.ConfirmationToken
	}
	recovery := func(u *models.User, now *time.Time) (string, models.OneTimeTokenType) {
		u.RecoveryToken, u.RecoverySentAt = emailHash, now
		return emailHash, models.RecoveryToken
	}
	sms := func(u *models.User, now *time.Time) (string, models.OneTimeTokenType) {
		u.ConfirmationToken, u.ConfirmationSentAt = phoneHash, now
		return phoneHash, models.ConfirmationToken
	}
	cases := []struct {
		desc    string
		store   func(*models.User, *time.Time) (string, models.OneTimeTokenType)
		request func() *http.Request
	}{
		{"signup code", signup, post(map[string]string{"type": mail.SignupVerification, "email": email, "token": otp})},
		{"email code", recovery, post(map[string]string{"type": mail.EmailOTPVerification, "email": email, "token": otp})},
		{"magic link hash", recovery, post(map[string]string{"type": mail.MagicLinkVerification, "token_hash": emailHash})},
		{"text code", sms, post(map[string]string{"type": smsVerification, "phone": phone, "token": otp})},
		{"magic link", recovery, func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "http://localhost/verify?type=magiclink&token="+emailHash, nil)
		}},
	}
	for _, c := range cases {
		ts.Run(c.desc, func() {
			twice := 0
			for range 6 {
				ts.SetupTest()
				u, err := models.FindUserByEmailAndAudience(ts.API.db, email, ts.Config.JWT.Aud)
				ts.Require().NoError(err)
				now := time.Now()
				hash, kind := c.store(u, &now)
				ts.Require().NoError(ts.API.db.Update(u))
				ts.Require().NoError(models.CreateOneTimeToken(ts.API.db, u.ID, email, hash, kind))

				signedIn := ts.sendTogether(c.request(), c.request())
				ts.Require().NotZero(signedIn, "nobody signed in")
				if signedIn == 2 {
					twice++
				}
			}
			ts.Zero(twice, "one code signed in twice")
		})
	}
}

// sendTogether releases both requests at once and counts the ones that came back with a session.
func (ts *VerifyTestSuite) sendTogether(requests ...*http.Request) int {
	signedIn := make([]bool, len(requests))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for n, req := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := httptest.NewRecorder()
			ts.API.handler.ServeHTTP(w, req)
			if w.Code == http.StatusSeeOther {
				location, err := url.Parse(w.Header().Get("Location"))
				fragment, ferr := url.ParseQuery(location.Fragment)
				signedIn[n] = err == nil && ferr == nil && fragment.Get("access_token") != ""
				return
			}
			signedIn[n] = w.Code == http.StatusOK
		}()
	}
	close(start)
	wg.Wait()
	count := 0
	for _, ok := range signedIn {
		if ok {
			count++
		}
	}
	return count
}

// A secure email change started with PKCE needs the code from each address, in either form.
func (ts *VerifyTestSuite) TestSecureEmailChangeNeedsBothCodes() {
	const current, next = "test@example.com", "new@example.com"
	ts.Config.Mailer.SecureEmailChangeEnabled = true
	ts.Config.Mailer.Autoconfirm = false
	u, err := models.FindUserByEmailAndAudience(ts.API.db, current, ts.Config.JWT.Aud)
	ts.Require().NoError(err)
	now := time.Now()
	u.EmailChange, u.EmailChangeSentAt = next, &now
	u.EmailChangeTokenCurrent = PKCEPrefix + crypto.GenerateTokenHash(current, "111111")
	u.EmailChangeTokenNew = PKCEPrefix + crypto.GenerateTokenHash(next, "222222")
	ts.Require().NoError(ts.API.db.Update(u))
	ts.Require().NoError(models.CreateOneTimeToken(ts.API.db, u.ID, current, u.EmailChangeTokenCurrent, models.EmailChangeTokenCurrent))
	ts.Require().NoError(models.CreateOneTimeToken(ts.API.db, u.ID, next, u.EmailChangeTokenNew, models.EmailChangeTokenNew))

	verify := func(email, token string) int {
		raw, err := json.Marshal(map[string]string{"type": mail.EmailChangeVerification, "email": email, "token": token})
		ts.Require().NoError(err)
		req := httptest.NewRequest(http.MethodPost, "http://localhost/verify", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		ts.API.handler.ServeHTTP(w, req)
		return w.Code
	}
	emailNow := func() string {
		stored, err := models.FindUserByID(ts.API.db, u.ID)
		ts.Require().NoError(err)
		return stored.GetEmail()
	}
	ts.Equal(http.StatusOK, verify(next, "222222"))
	ts.Equal(http.StatusForbidden, verify(next, "222222"), "the same code again")
	ts.Equal(current, emailNow(), "one address is not enough")
	ts.Equal(http.StatusOK, verify(current, "111111"))
	ts.Equal(next, emailNow())
}

// A code held by the text provider answers for the number it was checked against.
func (ts *VerifyTestSuite) TestProviderHeldCodeAnswersForItsNumber() {
	checked := &models.User{Phone: "1", PhoneChange: "2"}
	ts.True(stillHoldsToken(checked, &models.User{Phone: "1", PhoneChange: "2"}, "hash"))
	ts.False(stillHoldsToken(checked, &models.User{Phone: "1", PhoneChange: "3"}, "hash"))
	ts.False(stillHoldsToken(checked, &models.User{Phone: "2"}, "hash"))
}

// The same through the handler: the number changes while the provider is checking the code.
func (ts *VerifyTestSuite) TestNumberChangedWhileTheProviderChecksItsCode() {
	const checked, next = "15550000001", "15550000002"
	sms, mock := ts.Config.Sms, sms_provider.MockProvider
	defer func() { ts.Config.Sms, sms_provider.MockProvider = sms, mock }()
	sms_provider.MockProvider = nil
	ts.Config.Sms.Provider = "twilio_verify"
	ts.Config.Sms.TwilioVerify = conf.TwilioVerifyProviderConfiguration{AccountSid: "AC", AuthToken: "token", MessageServiceSid: "VA"}
	defer gock.OffAll()

	for _, changes := range []bool{true, false} {
		ts.SetupTest()
		u, err := models.FindUserByEmailAndAudience(ts.API.db, "test@example.com", ts.Config.JWT.Aud)
		ts.Require().NoError(err)
		now := time.Now()
		u.PhoneChange, u.PhoneChangeSentAt = checked, &now
		ts.Require().NoError(ts.API.db.UpdateOnly(u, "phone_change", "phone_change_sent_at"))
		gock.New("https://verify.twilio.com").Post("/v2/Services/VA/VerificationCheck").
			AddMatcher(func(*http.Request, *gock.Request) (bool, error) {
				if !changes {
					return true, nil
				}
				return true, ts.API.db.RawQuery("UPDATE users SET phone_change = ? WHERE id = ?", next, u.ID).Exec()
			}).
			Reply(http.StatusOK).JSON(map[string]any{"status": "approved", "valid": true})

		raw, err := json.Marshal(map[string]string{"type": phoneChangeVerification, "phone": checked, "token": "123456"})
		ts.Require().NoError(err)
		req := httptest.NewRequest(http.MethodPost, "http://localhost/verify", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		ts.API.handler.ServeHTTP(w, req)

		stored, err := models.FindUserByID(ts.API.db, u.ID)
		ts.Require().NoError(err)
		ts.True(gock.IsDone(), "the provider was asked")
		if changes {
			ts.Equal(http.StatusForbidden, w.Code, w.Body.String())
			ts.Equal("12345678", stored.GetPhone(), "neither number was confirmed by this code")
		} else {
			ts.Equal(http.StatusOK, w.Code, w.Body.String())
			ts.Equal(checked, stored.GetPhone())
		}
	}
}
