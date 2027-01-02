package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/supatype/server/internal/auth/crypto"
	"github.com/supatype/server/internal/auth/mailer/mockclient"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/ratelimit"
)

const (
	pendingEmail    = "pending@example.com"
	pendingPhone    = "447700900124"
	signupPassword  = "first-password-1"
	confirmationOTP = "123456"
)

// ConfirmationTestSuite covers what confirming an email or phone does to an
// account, and what signing up may do to an account that already exists.
type ConfirmationTestSuite struct {
	suite.Suite
	API    *API
	Config *conf.GlobalConfiguration
	Mailer *mockclient.MockMailer
	base   conf.GlobalConfiguration
}

func TestAccountConfirmation(t *testing.T) {
	mailer := &mockclient.MockMailer{}
	api, config, err := setupAPIForTest(WithMailer(mailer))
	require.NoError(t, err)
	defer api.db.Close()

	suite.Run(t, &ConfirmationTestSuite{API: api, Config: config, Mailer: mailer, base: *config})
}

func (ts *ConfirmationTestSuite) SetupTest() {
	ts.Require().NoError(models.TruncateAll(ts.API.db))
	*ts.Config = ts.base
	ts.Mailer.Reset()
	ts.Config.External.Email.Enabled = true
	ts.Config.External.Phone.Enabled = true
	ts.Config.Mailer.Autoconfirm = false
	ts.Config.Sms.Autoconfirm = false
	ts.Config.Sms.TestOTP = map[string]string{pendingPhone: confirmationOTP}
	ts.Config.SMTP.MaxFrequency = 0
	ts.Config.Sms.MaxFrequency = 0
	// the suite sends more than one server's hourly allowance
	ts.API.limiterOpts.Email = ratelimit.New(conf.Rate{Events: 1000, OverTime: time.Hour})
}

func (ts *ConfirmationTestSuite) request(method, path, bearer string, body map[string]interface{}) (int, map[string]interface{}) {
	var raw bytes.Buffer
	ts.Require().NoError(json.NewEncoder(&raw).Encode(body))
	req := httptest.NewRequest(method, "http://localhost"+path, &raw)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	ts.API.handler.ServeHTTP(w, req)
	out := map[string]interface{}{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (ts *ConfirmationTestSuite) post(path string, body map[string]interface{}) (int, map[string]interface{}) {
	return ts.request(http.MethodPost, path, "", body)
}

func (ts *ConfirmationTestSuite) ok(path string, body map[string]interface{}) map[string]interface{} {
	code, out := ts.post(path, body)
	ts.Require().Equal(http.StatusOK, code, "%s: %v", path, out)
	return out
}

func (ts *ConfirmationTestSuite) adminToken() string {
	claims := &AccessTokenClaims{Role: "supatype_admin"}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(ts.Config.JWT.Secret))
	ts.Require().NoError(err)
	return token
}

func (ts *ConfirmationTestSuite) admin(method, path string, body map[string]interface{}) (int, map[string]interface{}) {
	return ts.request(method, path, ts.adminToken(), body)
}

func (ts *ConfirmationTestSuite) byEmail(email string) *models.User {
	u, err := models.FindUserByEmailAndAudience(ts.API.db, email, ts.Config.JWT.Aud)
	ts.Require().NoError(err)
	return u
}

func (ts *ConfirmationTestSuite) newUser(phone, email string, confirm ...func(*models.User, time.Time)) *models.User {
	u, err := models.NewUser(phone, email, signupPassword, ts.Config.JWT.Aud, nil)
	ts.Require().NoError(err)
	now := time.Now()
	for _, c := range confirm {
		c(u, now)
	}
	ts.Require().NoError(ts.API.db.Create(u))
	return u
}

func emailConfirmed(u *models.User, now time.Time) { u.EmailConfirmedAt = &now }
func phoneConfirmed(u *models.User, now time.Time) { u.PhoneConfirmedAt = &now }

// mail stands in for the code the server sent: it makes confirmationOTP the one
// the account is waiting for in the given column.
func (ts *ConfirmationTestSuite) mail(u *models.User, tokenType models.OneTimeTokenType, sentTo string) string {
	hash := crypto.GenerateTokenHash(sentTo, confirmationOTP)
	now := time.Now()
	switch tokenType {
	case models.ConfirmationToken:
		u.ConfirmationToken, u.ConfirmationSentAt = hash, &now
	case models.RecoveryToken:
		u.RecoveryToken, u.RecoverySentAt = hash, &now
	}
	ts.Require().NoError(ts.API.db.Update(u))
	ts.Require().NoError(models.CreateOneTimeToken(ts.API.db, u.ID, sentTo, hash, tokenType))
	return hash
}

func (ts *ConfirmationTestSuite) verifyEmail(kind string) {
	ts.ok("/verify", map[string]interface{}{"type": kind, "email": pendingEmail, "token": confirmationOTP})
}

func (ts *ConfirmationTestSuite) passwordSignIn(field, value string) int {
	code, _ := ts.post("/token?grant_type=password", map[string]interface{}{field: value, "password": signupPassword})
	return code
}

func (ts *ConfirmationTestSuite) signUp() {
	ts.ok("/signup", map[string]interface{}{"email": pendingEmail, "password": signupPassword})
}
