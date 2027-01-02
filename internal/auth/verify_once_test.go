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
