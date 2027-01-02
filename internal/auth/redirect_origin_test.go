package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/stretchr/testify/require"
)

// A return address on the site's host but not its origin falls back to the site URL.
func (ts *VerifyTestSuite) TestVerifyReturnsOnlyToTheSiteOrigin() {
	site, err := url.Parse(ts.Config.SiteURL)
	require.NoError(ts.T(), err)
	for _, target := range []string{"http://" + site.Host + "/x", "https://" + site.Host + ":8443/x"} {
		req := httptest.NewRequest(http.MethodGet,
			"http://localhost/verify?type=signup&token=unknown&redirect_to="+url.QueryEscape(target), nil)
		w := httptest.NewRecorder()
		ts.API.handler.ServeHTTP(w, req)

		location, err := url.Parse(w.Header().Get("Location"))
		require.NoError(ts.T(), err)
		ts.Equal(site.Scheme, location.Scheme, target)
		ts.Equal(site.Host, location.Host, target)
	}
}
