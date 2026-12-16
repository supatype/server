package cimd

import (
	"strings"
	"testing"
)

const testURL = "https://app.example.com/client.json"

func doc(extra string) []byte {
	base := `"client_id":"` + testURL + `","client_name":"Acme","redirect_uris":["http://127.0.0.1:33418/cb","https://app.example.com/cb"]`
	if extra != "" {
		base += "," + extra
	}
	return []byte("{" + base + "}")
}

func TestParseDocumentAccepts(t *testing.T) {
	d, err := ParseDocument(doc(`"client_uri":"https://app.example.com","token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"],"response_types":["code"],"logo_uri":"https://app.example.com/l.png"`), testURL)
	if err != nil {
		t.Fatalf("rejected a good document: %v", err)
	}
	if d.ClientID != testURL || d.ClientName != "Acme" || d.ClientURI != "https://app.example.com" {
		t.Errorf("unexpected document %+v", d)
	}
	if !d.HasRedirectURI("https://app.example.com/cb") || d.HasRedirectURI("https://app.example.com/cb/") || d.HasRedirectURI("https://evil.example/cb") {
		t.Errorf("redirect matching is not exact")
	}
	if strings.Join(d.GrantTypes, ",") != "authorization_code,refresh_token" {
		t.Errorf("grant types = %v", d.GrantTypes)
	}
	if d.TokenEndpointAuthMethod != "none" {
		t.Errorf("auth method = %q", d.TokenEndpointAuthMethod)
	}
}

func TestParseDocumentAcceptsPreferredAuthMethodWhenNoneSupported(t *testing.T) {
	body := doc(`"token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none","private_key_jwt"],"jwks_uri":"https://chatgpt.com/oauth/jwks.json","grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:jwt-bearer"]`)
	d, err := ParseDocument(body, testURL)
	if err != nil {
		t.Fatalf("rejected a document that permits public client auth: %v", err)
	}
	if d.TokenEndpointAuthMethod != authMethodNone {
		t.Errorf("auth method = %q, want none", d.TokenEndpointAuthMethod)
	}
	if strings.Join(d.GrantTypes, ",") != "authorization_code,refresh_token" {
		t.Errorf("grant types = %v", d.GrantTypes)
	}
}

func TestParseDocumentAcceptsChatGPTMetadata(t *testing.T) {
	const chatGPTURL = "https://chatgpt.com/oauth/client.json"
	body := []byte(`{"client_id":"https://chatgpt.com/oauth/client.json","client_uri":"https://chatgpt.com/","redirect_uris":["https://chatgpt.com/connector_platform_oauth_redirect"],"client_name":"ChatGPT","logo_uri":"https://persistent.oaistatic.com/sonic/misc/openai-logo.png","token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none","private_key_jwt"],"grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:jwt-bearer"],"response_types":["code"],"token_endpoint_auth_signing_alg":"RS256","jwks_uri":"https://chatgpt.com/oauth/jwks.json"}`)
	d, err := ParseDocument(body, chatGPTURL)
	if err != nil {
		t.Fatalf("rejected ChatGPT metadata: %v", err)
	}
	if d.TokenEndpointAuthMethod != authMethodNone {
		t.Errorf("auth method = %q, want none", d.TokenEndpointAuthMethod)
	}
	if !d.HasRedirectURI("https://chatgpt.com/connector_platform_oauth_redirect") {
		t.Errorf("ChatGPT redirect URI was not kept")
	}
}

func TestDocumentLoopbackRedirectAllowsAnyPort(t *testing.T) {
	d, err := ParseDocument(doc(""), testURL)
	if err != nil {
		t.Fatal(err)
	}
	if !d.HasRedirectURI("http://127.0.0.1:65010/cb") || d.HasRedirectURI("http://127.0.0.1:65010/other") {
		t.Errorf("loopback redirect matching is wrong")
	}
}

func TestParseDocumentDefaults(t *testing.T) {
	d, err := ParseDocument(doc(""), testURL)
	if err != nil {
		t.Fatal(err)
	}
	if d.TokenEndpointAuthMethod != "none" {
		t.Errorf("absent auth method must be none, got %q", d.TokenEndpointAuthMethod)
	}
	if strings.Join(d.GrantTypes, ",") != "authorization_code" {
		t.Errorf("absent grant_types must default to authorization_code, got %v", d.GrantTypes)
	}
}

func TestParseDocumentFiltersUnsupportedGrantTypes(t *testing.T) {
	d, err := ParseDocument(doc(`"grant_types":["authorization_code","urn:ietf:params:oauth:grant-type:device_code"]`), testURL)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(d.GrantTypes, ",") != "authorization_code" {
		t.Errorf("grant types = %v", d.GrantTypes)
	}
}

func TestParseDocumentRejects(t *testing.T) {
	cases := map[string][]byte{
		"client_id mismatch":      []byte(`{"client_id":"https://other.example/c.json","redirect_uris":["https://a.example/cb"]}`),
		"client_id missing":       []byte(`{"redirect_uris":["https://a.example/cb"]}`),
		"client_id differs by /":  []byte(`{"client_id":"` + testURL + `/","redirect_uris":["https://a.example/cb"]}`),
		"no redirect_uris":        []byte(`{"client_id":"` + testURL + `"}`),
		"empty redirect_uris":     []byte(`{"client_id":"` + testURL + `","redirect_uris":[]}`),
		"redirect with fragment":  []byte(`{"client_id":"` + testURL + `","redirect_uris":["https://a.example/cb#x"]}`),
		"redirect not absolute":   []byte(`{"client_id":"` + testURL + `","redirect_uris":["/cb"]}`),
		"redirect with comma":     []byte(`{"client_id":"` + testURL + `","redirect_uris":["https://a.example/cb,x"]}`),
		"redirect javascript":     []byte(`{"client_id":"` + testURL + `","redirect_uris":["javascript:alert(1)"]}`),
		"client_secret":           doc(`"client_secret":"s3cret"`),
		"client_secret null":      doc(`"client_secret":null`),
		"client_secret_expires":   doc(`"client_secret_expires_at":0`),
		"secret basic":            doc(`"token_endpoint_auth_method":"client_secret_basic"`),
		"secret post":             doc(`"token_endpoint_auth_method":"client_secret_post"`),
		"secret jwt":              doc(`"token_endpoint_auth_method":"client_secret_jwt"`),
		"private_key_jwt":         doc(`"token_endpoint_auth_method":"private_key_jwt"`),
		"secret preferred":        doc(`"token_endpoint_auth_method":"client_secret_basic","token_endpoint_auth_methods_supported":["none"]`),
		"methods lists secret":    doc(`"token_endpoint_auth_methods_supported":["client_secret_basic","none"]`),
		"methods without none":    doc(`"token_endpoint_auth_methods_supported":["private_key_jwt"]`),
		"jwks and jwks_uri":       doc(`"jwks":{"keys":[]},"jwks_uri":"https://a.example/jwks"`),
		"private key in jwks":     doc(`"jwks":{"keys":[{"kty":"RSA","n":"x","e":"AQAB","d":"priv"}]}`),
		"grant types none usable": doc(`"grant_types":["client_credentials"]`),
		"response types none":     doc(`"response_types":["token"]`),
		"not json":                []byte(`<html>`),
		"array":                   []byte(`[]`),
		"trailing data":           append(doc(""), []byte(` {}`)...),
		"name not a string":       doc(`"client_name":5`),
		"client_uri not a string": doc(`"client_uri":5`),
		"name too long":           doc(`"client_name":"` + strings.Repeat("a", maxFieldLength+1) + `"`),
		"jwks not a key set":      doc(`"jwks":5`),
		"too many redirects":      []byte(`{"client_id":"` + testURL + `","redirect_uris":[` + strings.TrimSuffix(strings.Repeat(`"https://a.example/cb",`, 40), ",") + `]}`),
	}
	for name, body := range cases {
		if _, err := ParseDocument(body, testURL); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
}

func TestParseDocumentCleansDisplayFields(t *testing.T) {
	// The JSON escape for U+202E (a right-to-left override) is spelled with a placeholder so the
	// source carries no invisible character.
	extra := strings.ReplaceAll(`"client_name":"  Acme\u0000<BIDI> Corp\n  ","client_uri":"javascript:alert(1)"`, "<BIDI>", `\`+`u202e`)
	d, err := ParseDocument(doc(extra), testURL)
	if err != nil {
		t.Fatal(err)
	}
	if d.ClientName != "Acme Corp" {
		t.Errorf("client_name = %q, want control and bidi characters removed", d.ClientName)
	}
	if d.ClientURI != "" {
		t.Errorf("client_uri = %q, want a non-https URI dropped", d.ClientURI)
	}
	long := strings.Repeat("a", 500)
	d, err = ParseDocument(doc(`"client_name":"`+long+`"`), testURL)
	if err != nil {
		t.Fatal(err)
	}
	if n := len([]rune(d.ClientName)); n != MaxNameRunes {
		t.Errorf("client_name length = %d, want %d", n, MaxNameRunes)
	}
}

// A document's redirect URIs get the rule self-registered clients get: https, or http only for loopback (whatever
// the scheme's case), and none of the dangerous schemes.
func TestParseDocumentRedirectURIsFollowTheRegisteredClientRule(t *testing.T) {
	const id = "https://client.example/meta.json"
	for uri, ok := range map[string]bool{
		"https://client.example/cb":  true,
		"myapp://cb":                 false,
		"http://localhost:8080/cb":   true,
		"http://evil.example/cb":     false,
		"HTTP://evil/cb":             false,
		"about:blank":                false,
		"blob:x":                     false,
		"blob://x":                   false,
		"https://client.example/a,b": false,
		"https://client.example/#x":  false,
	} {
		body := `{"client_id":"` + id + `","redirect_uris":["` + uri + `"]}`
		_, err := ParseDocument([]byte(body), id)
		if (err == nil) != ok {
			t.Errorf("redirect_uri %q: err = %v, want ok=%v", uri, err, ok)
		}
	}
}

// client_uri is shown beside the client's name, so it must be on the host the client_id is.
func TestParseDocumentKeepsClientURIOnlyOnTheClientIDHost(t *testing.T) {
	for uri, want := range map[string]string{
		"https://app.example.com":        "https://app.example.com",
		"https://APP.example.com/about":  "https://APP.example.com/about",
		"https://other.example":          "",
		"https://app.example.com.evil.x": "",
		"https://user@app.example.com":   "",
		"http://app.example.com":         "",
	} {
		d, err := ParseDocument(doc(`"client_uri":"`+uri+`"`), testURL)
		if err != nil {
			t.Fatalf("%q: %v", uri, err)
		}
		if d.ClientURI != want {
			t.Errorf("client_uri %q kept as %q, want %q", uri, d.ClientURI, want)
		}
	}
}

// A key set of public keys is fine: only private key material is refused.
func TestParseDocumentAcceptsAPublicJWKS(t *testing.T) {
	body := doc(`"jwks":{"keys":[{"kty":"RSA","n":"x","e":"AQAB"}]}`)
	if _, err := ParseDocument(body, testURL); err != nil {
		t.Errorf("a public key set was refused: %v", err)
	}
}
