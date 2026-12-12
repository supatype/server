package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
)

// grantRequest builds a /token request with a form-encoded body. Neither test below needs a
// database: a request refused as an unsupported grant is answered before the API touches storage.
func grantRequest(query string, form url.Values) *http.Request {
	target := "http://localhost/token"
	if query != "" {
		target += "?" + query
	}
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

// tokenAPI is an API with no database and no limiters, which is all Token needs to refuse a grant:
// it reads the limiter set before it looks at the grant, so the set must exist.
func tokenAPI() *API {
	return &API{limiterOpts: &LimiterOptions{}}
}

func requireUnsupportedGrant(t *testing.T, err error) {
	t.Helper()
	var httpErr *apierrors.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusBadRequest, httpErr.HTTPStatus)
	require.Equal(t, apierrors.ErrorCodeInvalidCredentials, httpErr.ErrorCode)
	require.Equal(t, "unsupported_grant_type", httpErr.Message)
}

// A grant named only in a form body is not a grant. On the old code the body was read, the password
// grant was picked, and the handler went on to the nil database (a panic), so this test failed there.
func TestTokenIgnoresGrantTypeInFormBody(t *testing.T) {
	req := grantRequest("", url.Values{"grant_type": {"password"}})

	err := tokenAPI().Token(httptest.NewRecorder(), req)

	requireUnsupportedGrant(t, err)
}

// When the query and the body disagree the query decides. The old code let the body win, so the
// password grant ran (and panicked on the nil database) instead of refusing the unknown query grant.
func TestTokenGrantTypeFromQueryWinsOverBody(t *testing.T) {
	req := grantRequest("grant_type=nonsense", url.Values{"grant_type": {"password"}})

	err := tokenAPI().Token(httptest.NewRecorder(), req)

	requireUnsupportedGrant(t, err)
}

// The captcha exemption follows the same grant the token handler runs. The old code read the body
// first, so a body saying refresh_token skipped captcha for a request the handler ran as a password
// sign-in, and a body saying password demanded captcha on a refresh.
func TestIsIgnoreCaptchaRouteReadsGrantFromQueryOnly(t *testing.T) {
	cases := map[string]struct {
		query string
		body  string
		want  bool
	}{
		"refresh in query":                  {query: "grant_type=refresh_token", want: true},
		"password in query":                 {query: "grant_type=password", want: false},
		"refresh only in body":              {body: "refresh_token", want: false},
		"query password, body refresh":      {query: "grant_type=password", body: "refresh_token", want: false},
		"query refresh, body password":      {query: "grant_type=refresh_token", body: "password", want: true},
		"query pkce, body password":         {query: "grant_type=pkce", body: "password", want: true},
		"no grant anywhere":                 {want: false},
		"unknown query grant, body refresh": {query: "grant_type=nonsense", body: "refresh_token", want: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			form := url.Values{}
			if tc.body != "" {
				form.Set("grant_type", tc.body)
			}
			require.Equal(t, tc.want, isIgnoreCaptchaRoute(grantRequest(tc.query, form)))
		})
	}
}
