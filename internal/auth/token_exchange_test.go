package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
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
	ts.trust(exchangeEntry("acme"))
}

// trust sets the trusted issuers and rebuilds the API's verifier over them, as a configuration
// reload does.
func (ts *TokenExchangeTestSuite) trust(entries ...conf.TrustedTokenIssuer) {
	ts.Config.TrustedTokenIssuers = conf.TrustedTokenIssuers(entries)
	ts.API.trustedTokens = trustedtoken.NewVerifier(ts.Config.TrustedTokenIssuers, ts.API.trustedKeys, ts.API.Now)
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
		Claims:        map[string]string{"app_metadata.account": "dest.host", "user_metadata.nick": "nick"},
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

type errorResponse struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

func (ts *TokenExchangeTestSuite) errorBody(w *httptest.ResponseRecorder) errorResponse {
	var body errorResponse
	require.NoError(ts.T(), json.NewDecoder(w.Result().Body).Decode(&body))
	return body
}

func (ts *TokenExchangeTestSuite) requireRefused(w *httptest.ResponseRecorder, name string) {
	require.Equal(ts.T(), http.StatusBadRequest, w.Code, name)
	body := ts.errorBody(w)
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
	require.Equal(ts.T(), "acme.example.com", resp.User.AppMetaData["account"])
	require.Equal(ts.T(), "ann", resp.User.UserMetaData["nick"])

	claims := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(resp.Token, claims)
	require.NoError(ts.T(), err)
	appMeta, _ := claims["app_metadata"].(map[string]any)
	require.Equal(ts.T(), "acme.example.com", appMeta["account"], "the mapped claim is in the access token")
}

func (ts *TokenExchangeTestSuite) TestFixedClaimsAreInTheIssuedToken() {
	entry := exchangeEntry("acme")
	entry.FixedClaims = map[string]string{"app_metadata.role": "member", "app_metadata.plan": "pro"}
	ts.trust(entry)

	claims := exchangeClaims("acme.example.com", "user-1")
	claims["role"] = "admin"
	w := ts.exchangeToken(ts.signed(claims, exchangeSecret))
	require.Equal(ts.T(), http.StatusOK, w.Code)
	resp := ts.decode(w)
	require.Equal(ts.T(), "member", resp.User.AppMetaData["role"], "the fixed claim is written, not the token's role")
	require.Equal(ts.T(), "pro", resp.User.AppMetaData["plan"])

	jwtClaims := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(resp.Token, jwtClaims)
	require.NoError(ts.T(), err)
	appMeta, _ := jwtClaims["app_metadata"].(map[string]any)
	require.Equal(ts.T(), "member", appMeta["role"], "the fixed claim is in the access token")
	require.Equal(ts.T(), "pro", appMeta["plan"])

	again := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)))
	require.Equal(ts.T(), resp.User.ID, again.User.ID)
	require.Equal(ts.T(), "member", again.User.AppMetaData["role"], "a later sign-in keeps the fixed claim")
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

func (ts *TokenExchangeTestSuite) TestTheSessionEndsAfterTheEntrysSessionLength() {
	cases := map[string]struct {
		seconds int
		want    time.Duration
	}{
		"one day by default":    {0, 24 * time.Hour},
		"set per entry to 1 hr": {3600, time.Hour},
	}
	for name, tc := range cases {
		entry := exchangeEntry("acme")
		entry.SessionLifetimeSeconds = tc.seconds
		ts.trust(entry)

		before := time.Now()
		resp := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)))

		session := ts.sessionOf(resp)
		require.NotNil(ts.T(), session.NotAfter, name)
		require.WithinDuration(ts.T(), before.Add(tc.want), *session.NotAfter, time.Minute, name)
	}
}

func (ts *TokenExchangeTestSuite) TestASignInRecordsTheUsersLastSignIn() {
	resp := ts.decode(ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)))

	user, err := models.FindUserByID(ts.API.db, resp.User.ID)
	require.NoError(ts.T(), err)
	require.NotNil(ts.T(), user.LastSignInAt)
	require.WithinDuration(ts.T(), time.Now(), *user.LastSignInAt, time.Minute)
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
	ts.trust(entry)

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
	ts.trust(exchangeEntry("acme"), second)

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
	require.Equal(ts.T(), "acme.example.com", resp.User.AppMetaData["account"])
}

func (ts *TokenExchangeTestSuite) TestRefusals() {
	// refused signs a good token after the edit has changed it.
	refused := func(edit func(jwt.MapClaims)) string {
		claims := exchangeClaims("acme.example.com", "user-1")
		edit(claims)
		return ts.signed(claims, exchangeSecret)
	}
	cases := map[string]string{
		"wrong audience":     refused(func(c jwt.MapClaims) { c["aud"] = "other" }),
		"expired":            refused(func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }),
		"not yet valid":      refused(func(c jwt.MapClaims) { c["nbf"] = time.Now().Add(time.Hour).Unix() }),
		"wrong secret":       ts.signed(exchangeClaims("acme.example.com", "user-1"), "another-secret-another-secret-0000"),
		"lookalike issuer":   refused(func(c jwt.MapClaims) { c["iss"] = "https://acme.example.com.evil.test/admin" }),
		"multi label issuer": refused(func(c jwt.MapClaims) { c["iss"] = "https://a.b.example.com/admin" }),
		"missing subject":    refused(func(c jwt.MapClaims) { delete(c, "sub") }),
		"missing tenant":     refused(func(c jwt.MapClaims) { delete(c, "dest") }),
		"not a token":        "abc",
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
	require.Equal(ts.T(), "invalid_request", ts.errorBody(w).Error)
}

func (ts *TokenExchangeTestSuite) TestNothingTrustedMeansTheGrantIsOff() {
	ts.trust()
	w := ts.exchangeToken(ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret))
	require.Equal(ts.T(), http.StatusBadRequest, w.Code)
	require.Equal(ts.T(), "unsupported_grant_type", ts.errorBody(w).Error)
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

func TestMetadataHolds(t *testing.T) {
	cases := []struct {
		name    string
		stored  map[string]any
		updates map[string]any
		want    bool
	}{
		{"nothing to write", map[string]any{"a": "x"}, map[string]any{}, true},
		{"nothing stored, nothing to write", nil, nil, true},
		{"same string", map[string]any{"a": "x", "b": 1.0}, map[string]any{"a": "x"}, true},
		{"same boolean", map[string]any{"a": true}, map[string]any{"a": true}, true},
		{"different string", map[string]any{"a": "x"}, map[string]any{"a": "y"}, false},
		{"key not stored", map[string]any{"b": "x"}, map[string]any{"a": "x"}, false},
		{"nothing stored", nil, map[string]any{"a": "x"}, false},
		{"one of two differs", map[string]any{"a": "x", "b": "y"}, map[string]any{"a": "x", "b": "z"}, false},
		{"a number of another Go type is written again", map[string]any{"n": 42.0}, map[string]any{"n": json.Number("42")}, false},
		{"a different type is different", map[string]any{"a": "true"}, map[string]any{"a": true}, false},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, metadataHolds(tc.stored, tc.updates), tc.name)
	}
}

func TestCheckStoredTenant(t *testing.T) {
	res := &trustedtoken.Result{Integration: "acme", Tenant: "acme.example.com"}
	cases := []struct {
		name    string
		stored  map[string]any
		tenant  string
		refused bool
	}{
		{"no metadata at all is first sight", nil, "acme.example.com", false},
		{"missing key is first sight", map[string]any{"other": "x"}, "acme.example.com", false},
		{"same tenant", map[string]any{"tenant": "acme.example.com"}, "acme.example.com", false},
		{"another tenant", map[string]any{"tenant": "beta.example.com"}, "acme.example.com", true},
		{"stored number", map[string]any{"tenant": 42.0}, "acme.example.com", true},
		{"stored object", map[string]any{"tenant": map[string]any{"id": "acme.example.com"}}, "acme.example.com", true},
		{"stored null", map[string]any{"tenant": nil}, "acme.example.com", true},
		{"stored empty string", map[string]any{"tenant": ""}, "acme.example.com", true},
		{"token names no tenant", map[string]any{"tenant": 42.0}, "", false},
	}
	for _, tc := range cases {
		user := &models.User{AppMetaData: tc.stored}
		r := *res
		r.Tenant = tc.tenant
		err := checkStoredTenant(user, &r)
		if !tc.refused {
			require.NoError(t, err, tc.name)
			continue
		}
		var refusal *trustedtoken.Refusal
		require.ErrorAs(t, err, &refusal, tc.name)
		require.Equal(t, trustedtoken.ReasonTenantMoved, refusal.Reason, tc.name)
	}
}

// fakeObtainer stands in for the integrations hook. It records every call and answers as told.
type fakeObtainer struct {
	obtainErr   error
	lookupErr   error
	values      map[string]any
	obtained    []string
	lookedUp    int
	lookupHeld  map[string]any
	obtainDelay time.Duration
}

func (f *fakeObtainer) ObtainOnSignIn(ctx context.Context, integration, tenant, subjectToken string) error {
	f.obtained = append(f.obtained, integration+"|"+tenant+"|"+subjectToken)
	if f.obtainDelay > 0 {
		select {
		case <-time.After(f.obtainDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f.obtainErr
}

func (f *fakeObtainer) SessionValues(_ context.Context, _, _ string, held map[string]any) (map[string]any, error) {
	f.lookedUp++
	f.lookupHeld = held
	return f.values, f.lookupErr
}

// obtainBy wires a fake obtainer into the API for the rest of the test.
func (ts *TokenExchangeTestSuite) obtainBy(f *fakeObtainer) {
	ts.API.keyObtainer = f
	ts.T().Cleanup(func() { ts.API.keyObtainer = nil })
}

func (ts *TokenExchangeTestSuite) signInOnce() (*httptest.ResponseRecorder, string) {
	tok := ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)
	return ts.exchangeToken(tok), tok
}

func (ts *TokenExchangeTestSuite) TestAKeyIsObtainedOnceForTheTenant() {
	f := &fakeObtainer{}
	ts.obtainBy(f)
	w, tok := ts.signInOnce()
	require.Equal(ts.T(), http.StatusOK, w.Code)
	require.Equal(ts.T(), []string{"acme|acme.example.com|" + tok}, f.obtained)
}

func (ts *TokenExchangeTestSuite) TestAFailedKeyFetchStillSignsTheUserIn() {
	f := &fakeObtainer{obtainErr: errors.New("outside service refused"), values: map[string]any{"account_id": "1234"}}
	ts.obtainBy(f)
	w, _ := ts.signInOnce()
	require.Equal(ts.T(), http.StatusOK, w.Code)
	require.NotEmpty(ts.T(), ts.decode(w).Token)
	require.Zero(ts.T(), f.lookedUp, "no lookup is made without a key")
}

func (ts *TokenExchangeTestSuite) TestAFailedKeyFetchLogsNoSecret() {
	hook := logtest.NewGlobal()
	ts.T().Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })
	f := &fakeObtainer{obtainErr: errors.New("outside service refused")}
	ts.obtainBy(f)
	tok := ts.signed(exchangeClaims("acme.example.com", "user-1"), exchangeSecret)
	w := ts.exchangeToken(tok)

	require.Equal(ts.T(), http.StatusOK, w.Code)
	var warned bool
	for _, e := range hook.AllEntries() {
		line, err := e.String()
		require.NoError(ts.T(), err)
		require.NotContains(ts.T(), line, tok, "the subject token is never logged")
		if e.Data["status"] == "key_unavailable" {
			warned = true
			require.Equal(ts.T(), "acme", e.Data["integration"])
			require.Equal(ts.T(), "acme.example.com", e.Data["tenant"])
		}
	}
	require.True(ts.T(), warned, "the failure is logged with integration, tenant and status")
}

func (ts *TokenExchangeTestSuite) TestAKeyFetchIsStoppedAfterItsTimeout() {
	f := &fakeObtainer{obtainDelay: time.Hour}
	ts.obtainBy(f)
	start := time.Now()
	w, _ := ts.signInOnce()
	require.Equal(ts.T(), http.StatusOK, w.Code)
	require.Less(ts.T(), time.Since(start), keyObtainTimeout+5*time.Second)
}

func (ts *TokenExchangeTestSuite) TestSessionValuesAreInTheIssuedToken() {
	f := &fakeObtainer{values: map[string]any{"account_id": "1234"}}
	ts.obtainBy(f)
	w, _ := ts.signInOnce()
	require.Equal(ts.T(), http.StatusOK, w.Code)
	resp := ts.decode(w)
	require.Equal(ts.T(), 1, f.lookedUp)
	require.Empty(ts.T(), f.lookupHeld, "the lookup ran before the user existed, so before the sign-in transaction")
	require.Equal(ts.T(), "1234", resp.User.AppMetaData["account_id"])

	claims := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(resp.Token, claims)
	require.NoError(ts.T(), err)
	appMeta, _ := claims["app_metadata"].(map[string]any)
	require.Equal(ts.T(), "1234", appMeta["account_id"], "the looked-up value is in the access token")

	stored, err := models.FindUserByID(ts.API.db, resp.User.ID)
	require.NoError(ts.T(), err)
	require.Equal(ts.T(), "1234", stored.AppMetaData["account_id"], "and kept for the next sign-in")
}

func (ts *TokenExchangeTestSuite) TestTheLookupSeesWhatTheUserAlreadyHolds() {
	f := &fakeObtainer{values: map[string]any{"account_id": "1234"}}
	ts.obtainBy(f)
	ts.signInOnce()
	f.values = nil
	w, _ := ts.signInOnce()
	require.Equal(ts.T(), http.StatusOK, w.Code)
	require.Equal(ts.T(), "1234", f.lookupHeld["account_id"], "the stored value is handed over, so the hook makes no call")
	require.Equal(ts.T(), "1234", ts.decode(w).User.AppMetaData["account_id"])
}

func (ts *TokenExchangeTestSuite) TestAFailedLookupSignsInWithoutTheValues() {
	f := &fakeObtainer{lookupErr: errors.New("lookup refused")}
	ts.obtainBy(f)
	w, _ := ts.signInOnce()
	require.Equal(ts.T(), http.StatusOK, w.Code)
	require.NotContains(ts.T(), ts.decode(w).User.AppMetaData, "account_id")
}

func (ts *TokenExchangeTestSuite) TestNothingIsCalledWhenNoObtainerIsWired() {
	w, _ := ts.signInOnce()
	require.Equal(ts.T(), http.StatusOK, w.Code)
}
