package oauthserver

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// A form-encoded token request, the shape OAuth clients send, carries `resource` like
// every other field. Dropping it left the check that a code is redeemed for the
// resource it was authorised for running only on JSON requests.
func TestReadTokenParamsReadsEveryFormField(t *testing.T) {
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {"c"}, "refresh_token": {"r"},
		"redirect_uri": {"http://127.0.0.1/cb"}, "client_id": {"id"}, "client_secret": {"s"},
		"code_verifier": {"v"}, "resource": {"https://p.example/mcp"},
	}
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	got, err := readTokenParams(req)
	if err != nil {
		t.Fatal(err)
	}
	want := OAuthTokenParams{
		GrantType: "authorization_code", Code: "c", RefreshToken: "r", RedirectURI: "http://127.0.0.1/cb",
		ClientID: "id", ClientSecret: "s", CodeVerifier: "v", Resource: "https://p.example/mcp",
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestReadTokenParamsReadsJSON(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/oauth/token",
		strings.NewReader(`{"grant_type":"refresh_token","refresh_token":"r","resource":"https://p.example/mcp"}`))
	req.Header.Set("Content-Type", "application/json")

	got, err := readTokenParams(req)
	if err != nil {
		t.Fatal(err)
	}
	if got.GrantType != "refresh_token" || got.RefreshToken != "r" || got.Resource != "https://p.example/mcp" {
		t.Fatalf("got %+v", got)
	}
}
