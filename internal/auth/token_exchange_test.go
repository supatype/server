package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/trustedtoken"
	"github.com/supatype/server/internal/conf"
)

const (
	exchangeSecret = "0123456789abcdef0123456789abcdef"
	exchangeAud    = "client-1"
)

type TokenExchangeTestSuite struct {
	suite.Suite
	API    *API
	Config *conf.GlobalConfiguration
}

func TestTokenExchange(t *testing.T) {
	api, config, err := setupAPIForTest()
	require.NoError(t, err)

	ts := &TokenExchangeTestSuite{
		API:    api,
		Config: config,
	}
	defer api.db.Close()

	suite.Run(t, ts)
}

func (ts *TokenExchangeTestSuite) SetupTest() {
	models.TruncateAll(ts.API.db)
	ts.Config.DisableSignup = false
	ts.Config.TrustedTokenIssuers = conf.TrustedTokenIssuers{exchangeEntry("acme")}
}

func exchangeEntry(name string) conf.TrustedTokenIssuer {
	return conf.TrustedTokenIssuer{
		Name:     name,
		Alg:      "HS256",
		Secret:   exchangeSecret,
		Issuer:   "https://*.example.com/admin",
		Audience: exchangeAud,
		Subject:  []string{"dest.host", "sub"},
		Tenant:   "dest.host",
		// TenantPattern is a host name under example.com.
		TenantPattern: `[a-z0-9-]+\.example\.com`,
		Claims:        map[string]string{"app_metadata.shop": "dest.host", "user_metadata.nick": "nick"},
	}
}

func exchangeClaims(host, sub string) jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"iss":  "https://" + host + "/admin",
		"aud":  exchangeAud,
		"sub":  sub,
		"dest": map[string]any{"host": host},
		"nick": "ann",
		"iat":  now.Unix(),
		"nbf":  now.Unix(),
		"exp":  now.Add(time.Minute).Unix(),
	}
}

func (ts *TokenExchangeTestSuite) signed(claims jwt.MapClaims, secret string) string {
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	require.NoError(ts.T(), err)
	return tok
}

func (ts *TokenExchangeTestSuite) exchange(body map[string]any, target string) *httptest.ResponseRecorder {
	var buffer bytes.Buffer
	require.NoError(ts.T(), json.NewEncoder(&buffer).Encode(body))

	req := httptest.NewRequest(http.MethodPost, target, &buffer)
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	ts.API.handler.ServeHTTP(w, req)
	return w
}

func (ts *TokenExchangeTestSuite) exchangeToken(tok string) *httptest.ResponseRecorder {
	return ts.exchange(map[string]any{"subject_token": tok}, "http://localhost/token?grant_type=token_exchange")
}

func (ts *TokenExchangeTestSuite) decode(w *httptest.ResponseRecorder) AccessTokenResponse {
	var resp AccessTokenResponse
	require.NoError(ts.T(), json.NewDecoder(w.Result().Body).Decode(&resp))
	return resp
}

func (ts *TokenExchangeTestSuite) requireRefused(w *httptest.ResponseRecorder, name string) {
	require.Equal(ts.T(), http.StatusBadRequest, w.Code, name)
	var body struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	require.NoError(ts.T(), json.NewDecoder(w.Result().Body).Decode(&body))
	require.Equal(ts.T(), "invalid_grant", body.Error, name)
	require.Equal(ts.T(), "Invalid subject token", body.Description, name+": the reason is logged, never sent")
}

func (ts *TokenExchangeTestSuite) TestHappyPath() {
	w := ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret))
	require.Equal(ts.T(), http.StatusOK, w.Code)

	resp := ts.decode(w)
	require.NotEmpty(ts.T(), resp.Token)
	require.NotEmpty(ts.T(), resp.RefreshToken)
	require.Equal(ts.T(), "bearer", resp.TokenType)
	require.NotNil(ts.T(), resp.User)
	require.Empty(ts.T(), resp.User.GetEmail(), "no email is taken from an outside token")
	require.Equal(ts.T(), "acme.example.com", resp.User.AppMetaData["tenant"])
	require.Equal(ts.T(), "acme.example.com", resp.User.AppMetaData["shop"])
	require.Equal(ts.T(), "ann", resp.User.UserMetaData["nick"])

	claims := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(resp.Token, claims)
	require.NoError(ts.T(), err)
	appMeta, _ := claims["app_metadata"].(map[string]any)
	require.Equal(ts.T(), "acme.example.com", appMeta["shop"], "the mapped claim is in the access token")
}

// sessionOf loads the session an exchange response opened.
func (ts *TokenExchangeTestSuite) sessionOf(resp AccessTokenResponse) *models.Session {
	claims := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(resp.Token, claims)
	require.NoError(ts.T(), err)
	id, err := uuid.FromString(claims["session_id"].(string))
	require.NoError(ts.T(), err)
	session, err := models.FindSessionByID(ts.API.db, id, false)
	require.NoError(ts.T(), err)
	return session
}

func (ts *TokenExchangeTestSuite) TestTheSessionEndsOneDayAfterItWasCreatedByDefault() {
	before := time.Now()
	resp := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)))

	session := ts.sessionOf(resp)
	require.NotNil(ts.T(), session.NotAfter)
	require.WithinDuration(ts.T(), before.Add(24*time.Hour), *session.NotAfter, time.Minute)
}

func (ts *TokenExchangeTestSuite) TestTheSessionLengthIsSetPerEntry() {
	entry := exchangeEntry("acme")
	entry.SessionLifetimeSeconds = 3600
	ts.Config.TrustedTokenIssuers = conf.TrustedTokenIssuers{entry}

	before := time.Now()
	resp := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)))

	session := ts.sessionOf(resp)
	require.NotNil(ts.T(), session.NotAfter)
	require.WithinDuration(ts.T(), before.Add(time.Hour), *session.NotAfter, time.Minute)
}

func (ts *TokenExchangeTestSuite) TestASignInRecordsTheUsersLastSignIn() {
	resp := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)))

	user, err := models.FindUserByID(ts.API.db, resp.User.ID)
	require.NoError(ts.T(), err)
	require.NotNil(ts.T(), user.LastSignInAt)
	require.WithinDuration(ts.T(), time.Now(), *user.LastSignInAt, time.Minute)
}

func TestExchangeSessionEnd(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	res := &trustedtoken.Result{SessionLifetime: 90 * time.Minute}
	require.Equal(t, now.Add(90*time.Minute), *exchangeSessionEnd(now, res))
}

func (ts *TokenExchangeTestSuite) TestTheGrantIsAlsoReachableByItsStandardName() {
	tok := ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)
	w := ts.exchange(map[string]any{"subject_token": tok}, "http://localhost/token?grant_type=urn:ietf:params:oauth:grant-type:token-exchange")
	require.Equal(ts.T(), http.StatusOK, w.Code)
}

func (ts *TokenExchangeTestSuite) TestTheSamePersonGetsTheSameUser() {
	tok := ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)
	first := ts.decode(ts.exchangeToken(tok))
	second := ts.decode(ts.exchangeToken(tok))
	require.NotNil(ts.T(), first.User)
	require.NotNil(ts.T(), second.User)
	require.Equal(ts.T(), first.User.ID, second.User.ID)
}

func (ts *TokenExchangeTestSuite) TestAnotherTenantOrSubjectIsAnotherUser() {
	base := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)))
	otherTenant := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("beta.example.com", "user-1"), exchangeSecret)))
	otherSubject := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-2"), exchangeSecret)))
	require.NotEqual(ts.T(), base.User.ID, otherTenant.User.ID)
	require.NotEqual(ts.T(), base.User.ID, otherSubject.User.ID)
	require.Equal(ts.T(), "beta.example.com", otherTenant.User.AppMetaData["tenant"])
}

func (ts *TokenExchangeTestSuite) TestTheSameSubjectUnderAnotherTenantIsAnotherUserWhenTheTenantIsNotListed() {
	entry := exchangeEntry("acme")
	entry.Subject = []string{"sub"}
	ts.Config.TrustedTokenIssuers = conf.TrustedTokenIssuers{entry}

	first := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)))
	second := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("beta.example.com", "user-1"), exchangeSecret)))
	require.NotNil(ts.T(), first.User)
	require.NotNil(ts.T(), second.User)
	require.NotEqual(ts.T(), first.User.ID, second.User.ID)
	require.Equal(ts.T(), "acme.example.com", first.User.AppMetaData["tenant"])
	require.Equal(ts.T(), "beta.example.com", second.User.AppMetaData["tenant"])

	again := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)))
	require.Equal(ts.T(), first.User.ID, again.User.ID)
	require.Equal(ts.T(), "acme.example.com", again.User.AppMetaData["tenant"], "the first user's tenant did not flip")
}

func (ts *TokenExchangeTestSuite) TestAnExistingUsersStoredTenantMustMatchTheToken() {
	tok := ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)
	first := ts.decode(ts.exchangeToken(tok))
	require.NotNil(ts.T(), first.User)

	user, err := models.FindUserByID(ts.API.db, first.User.ID)
	require.NoError(ts.T(), err)
	require.NoError(ts.T(), user.UpdateAppMetaData(ts.API.db, map[string]any{"tenant": "beta.example.com"}))

	ts.requireRefused(ts.exchangeToken(tok), "stored tenant differs")
	reloaded, err := models.FindUserByID(ts.API.db, first.User.ID)
	require.NoError(ts.T(), err)
	require.Equal(ts.T(), "beta.example.com", reloaded.AppMetaData["tenant"], "the refused exchange changed nothing")
}

func (ts *TokenExchangeTestSuite) TestTheSameSubjectInAnotherEntryIsAnotherUser() {
	second := exchangeEntry("globex")
	second.Issuer = "https://*.example.org/admin"
	ts.Config.TrustedTokenIssuers = conf.TrustedTokenIssuers{exchangeEntry("acme"), second}

	claims := exchangeClaims("acme.example.com", "user-1")
	first := ts.decode(ts.exchangeToken(ts.signed(claims, exchangeSecret)))

	claims["iss"] = "https://acme.example.org/admin"
	other := ts.decode(ts.exchangeToken(ts.signed(claims, exchangeSecret)))
	require.NotEqual(ts.T(), first.User.ID, other.User.ID, "identities are namespaced by the entry")
}

func (ts *TokenExchangeTestSuite) TestAnOutsideTokenCannotSignInAsAnExistingPasswordUser() {
	existing, err := models.NewUser("", "ann@example.com", "password", ts.Config.JWT.Aud, nil)
	require.NoError(ts.T(), err)
	now := time.Now()
	existing.EmailConfirmedAt = &now
	require.NoError(ts.T(), ts.API.db.Create(existing))

	claims := exchangeClaims("acme.example.com", "ann@example.com")
	claims["email"] = "ann@example.com"
	claims["email_verified"] = true
	w := ts.exchangeToken(ts.signed(claims, exchangeSecret))
	require.Equal(ts.T(), http.StatusOK, w.Code)

	resp := ts.decode(w)
	require.NotEqual(ts.T(), existing.ID, resp.User.ID)
	require.Empty(ts.T(), resp.User.GetEmail())

	reloaded, err := models.FindUserByID(ts.API.db, existing.ID)
	require.NoError(ts.T(), err)
	require.Nil(ts.T(), reloaded.AppMetaData["tenant"], "the existing user is untouched")
}

func (ts *TokenExchangeTestSuite) TestTenantAndSubjectComeOnlyFromTheToken() {
	body := map[string]any{
		"subject_token": ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret),
		"tenant":        "evil.example.com",
		"sub":           "admin",
		"dest":          map[string]any{"host": "evil.example.com"},
		"app_metadata":  map[string]any{"tenant": "evil.example.com"},
	}
	w := ts.exchange(body, "http://localhost/token?grant_type=token_exchange&tenant=evil.example.com&sub=admin")
	require.Equal(ts.T(), http.StatusOK, w.Code)

	resp := ts.decode(w)
	require.Equal(ts.T(), "acme.example.com", resp.User.AppMetaData["tenant"])
	require.Equal(ts.T(), "acme.example.com", resp.User.AppMetaData["shop"])
}

func (ts *TokenExchangeTestSuite) TestRefusals() {
	good := func() jwt.MapClaims { return exchangeClaims("acme.example.com", "user-1") }
	cases := map[string]string{
		"wrong audience": ts.signed(func() jwt.MapClaims { c := good(); c["aud"] = "other"; return c }(), exchangeSecret),
		"expired": ts.signed(func() jwt.MapClaims {
			c := good()
			c["exp"] = time.Now().Add(-time.Hour).Unix()
			return c
		}(), exchangeSecret),
		"not yet valid": ts.signed(func() jwt.MapClaims {
			c := good()
			c["nbf"] = time.Now().Add(time.Hour).Unix()
			return c
		}(), exchangeSecret),
		"wrong secret": ts.signed(good(), "another-secret-another-secret-0000"),
		"lookalike issuer": ts.signed(func() jwt.MapClaims {
			c := good()
			c["iss"] = "https://acme.example.com.evil.test/admin"
			return c
		}(), exchangeSecret),
		"multi label issuer": ts.signed(func() jwt.MapClaims {
			c := good()
			c["iss"] = "https://a.b.example.com/admin"
			return c
		}(), exchangeSecret),
		"missing subject": ts.signed(func() jwt.MapClaims { c := good(); delete(c, "sub"); return c }(), exchangeSecret),
		"missing tenant":  ts.signed(func() jwt.MapClaims { c := good(); delete(c, "dest"); return c }(), exchangeSecret),
		"not a token":     "abc",
	}
	for name, tok := range cases {
		ts.requireRefused(ts.exchangeToken(tok), name)
	}
}

func (ts *TokenExchangeTestSuite) TestUnsignedTokenIsRefused() {
	tok, err := jwt.NewWithClaims(jwt.SigningMethodNone, exchangeClaims("acme.example.com", "user-1")).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(ts.T(), err)
	ts.requireRefused(ts.exchangeToken(tok), "unsigned token")
}

func (ts *TokenExchangeTestSuite) TestARefusedTokenCreatesNoUser() {
	ts.requireRefused(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), "another-secret-another-secret-0000")), "wrong secret")
	count, err := ts.API.db.Q().Count(&models.User{})
	require.NoError(ts.T(), err)
	require.Zero(ts.T(), count)
}

func (ts *TokenExchangeTestSuite) TestMissingTokenIsABadRequest() {
	w := ts.exchange(map[string]any{}, "http://localhost/token?grant_type=token_exchange")
	require.Equal(ts.T(), http.StatusBadRequest, w.Code)
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(ts.T(), json.NewDecoder(w.Result().Body).Decode(&body))
	require.Equal(ts.T(), "invalid_request", body.Error)
}

func (ts *TokenExchangeTestSuite) TestNothingTrustedMeansTheGrantIsOff() {
	ts.Config.TrustedTokenIssuers = nil
	w := ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret))
	require.Equal(ts.T(), http.StatusBadRequest, w.Code)
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(ts.T(), json.NewDecoder(w.Result().Body).Decode(&body))
	require.Equal(ts.T(), "unsupported_grant_type", body.Error)
}

func (ts *TokenExchangeTestSuite) TestSignupDisabledStopsANewUserButNotAKnownOne() {
	tok := ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)
	require.Equal(ts.T(), http.StatusOK, ts.exchangeToken(tok).Code)

	ts.Config.DisableSignup = true
	require.Equal(ts.T(), http.StatusOK, ts.exchangeToken(tok).Code, "a known user still signs in")

	fresh := ts.signed(exchangeClaims("acme.example.com", "user-2"), exchangeSecret)
	require.NotEqual(ts.T(), http.StatusOK, ts.exchangeToken(fresh).Code, "a new user is refused")
}

func (ts *TokenExchangeTestSuite) TestABannedUserIsRefused() {
	tok := ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)
	resp := ts.decode(ts.exchangeToken(tok))
	require.NotNil(ts.T(), resp.User)

	until := time.Now().Add(time.Hour)
	user, err := models.FindUserByID(ts.API.db, resp.User.ID)
	require.NoError(ts.T(), err)
	user.BannedUntil = &until
	require.NoError(ts.T(), ts.API.db.UpdateOnly(user, "banned_until"))

	w := ts.exchangeToken(tok)
	require.NotEqual(ts.T(), http.StatusOK, w.Code)
}
