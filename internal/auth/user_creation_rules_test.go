package auth

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// An administrator's password meets the same strength rules as a user's.
func (ts *ConfirmationTestSuite) TestAdminCreateChecksPasswordStrength() {
	ts.Config.Password.MinLength = 12
	code, out := ts.admin(http.MethodPost, "/admin/users", map[string]interface{}{"email": pendingEmail, "password": "short"})
	ts.Equal(http.StatusUnprocessableEntity, code, "%v", out)
	ts.Equal("weak_password", out["error_code"])

	// no password still makes an account, with a generated one
	code, out = ts.admin(http.MethodPost, "/admin/users", map[string]interface{}{"email": pendingEmail})
	ts.Equal(http.StatusOK, code, "%v", out)
}

// createdHookCalls turns the after-user-created hook on for the running test and
// returns a count of its calls.
func (ts *ExternalTestSuite) createdHookCalls() func() int {
	db := ts.API.db
	ts.T().Cleanup(func() {
		ts.NoError(db.RawQuery("drop function if exists auth.count_created_user(jsonb)").Exec())
		ts.NoError(db.RawQuery("drop table if exists auth.created_hook_calls").Exec())
	})
	for _, statement := range []string{
		"create table if not exists auth.created_hook_calls (id serial primary key)",
		`create or replace function auth.count_created_user(event jsonb) returns jsonb language plpgsql as
		 $$ begin insert into auth.created_hook_calls default values; return '{}'::jsonb; end $$`,
	} {
		ts.Require().NoError(db.RawQuery(statement).Exec())
	}
	hook := &ts.Config.Hook.AfterUserCreated
	previous := *hook
	ts.T().Cleanup(func() { *hook = previous })
	hook.Enabled, hook.URI = true, "pg-functions://postgres/auth/count_created_user"
	ts.Require().NoError(hook.PopulateExtensibilityPoint())

	return func() int {
		var calls struct {
			Count int `db:"count"`
		}
		ts.Require().NoError(db.RawQuery("select count(*) as count from auth.created_hook_calls").First(&calls))
		return calls.Count
	}
}

// githubSignIn goes through a whole sign-in with the stub provider and returns
// where it sent the browser.
func (ts *ExternalTestSuite) githubSignIn(person string) *url.URL {
	start, err := url.Parse(performAuthorizationRequest(ts, "github", "").Header().Get("Location"))
	ts.Require().NoError(err)
	end, err := url.Parse(ts.providerCallback(person, start.Query().Get("state")).Header().Get("Location"))
	ts.Require().NoError(err)
	return end
}

// The after-user-created hook runs when a provider sign-in creates the account,
// and not when that account signs in again. An account waiting for its email to
// be confirmed has been created too.
func (ts *ExternalTestSuite) TestAfterUserCreatedHookRunsOnce() {
	server := ts.stubProvider()
	defer server.Close()
	for person, code := range map[string]string{"first": "", "unverified": "provider_email_needs_verification"} {
		ts.Run(person, func() {
			ts.SetupTest()
			calls := ts.createdHookCalls()
			for range 2 {
				ts.Equal(code, ts.githubSignIn(person).Query().Get("error_code"))
				ts.Equal(1, calls())
			}
		})
	}
}

// signedIDToken starts an OpenID provider the server accepts and returns a token
// from it for an address it has not verified.
func (ts *ExternalTestSuite) signedIDToken() (issuer, token string) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	ts.Require().NoError(err)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/jwks" {
			ts.NoError(json.NewEncoder(w).Encode(map[string]interface{}{"keys": []map[string]string{{
				"kty": "RSA", "kid": "1", "alg": "RS256", "use": "sig", "e": "AQAB",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			}}}))
			return
		}
		ts.NoError(json.NewEncoder(w).Encode(map[string]string{
			"issuer": server.URL, "authorization_endpoint": server.URL + "/a", "token_endpoint": server.URL + "/t", "jwks_uri": server.URL + "/jwks",
		}))
	}))
	ts.T().Cleanup(server.Close)

	unsigned := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": server.URL, "aud": "client", "sub": "person", "email": "person@example.com", "email_verified": false,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	})
	unsigned.Header["kid"] = "1"
	token, err = unsigned.SignedString(key)
	ts.Require().NoError(err)
	return server.URL, token
}

// The same holds for a sign-in with an ID token.
func (ts *ExternalTestSuite) TestAfterUserCreatedHookRunsForIDToken() {
	issuer, token := ts.signedIDToken()
	previous := ts.Config.External.AllowedIdTokenIssuers
	defer func() { ts.Config.External.AllowedIdTokenIssuers = previous }()
	ts.Config.External.AllowedIdTokenIssuers = []string{issuer}
	calls := ts.createdHookCalls()

	body, err := json.Marshal(map[string]string{"id_token": token, "issuer": issuer, "client_id": "client"})
	ts.Require().NoError(err)
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "http://localhost/token?grant_type=id_token", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		ts.API.handler.ServeHTTP(w, req)
		ts.Equal(http.StatusUnprocessableEntity, w.Code, w.Body.String())
		ts.Equal("provider_email_needs_verification", responseErrorCode(w))
		ts.Equal(1, calls())
	}
}
