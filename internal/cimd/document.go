package cimd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/supatype/server/internal/redirecturi"
)

const (
	maxRedirectURIs = 20
	maxFieldLength  = 2048

	authMethodNone = "none"
)

// supportedGrantTypes and supportedResponseTypes are what the server can issue. The draft has the
// server filter a document's lists down to these and refuse when nothing is left.
var (
	supportedGrantTypes    = []string{"authorization_code", "refresh_token"}
	supportedResponseTypes = []string{"code"}
	// secretAuthMethods are barred from a metadata document: it is public, so it cannot hold a secret.
	secretAuthMethods = []string{"client_secret_basic", "client_secret_post", "client_secret_jwt"}
	// privateJWKMembers mark private or symmetric key material in a JWK.
	privateJWKMembers = []string{"d", "p", "q", "dp", "dq", "qi", "oth", "k"}
)

// Document is the validated subset of a client's metadata that the server uses. There is no logo
// field on purpose: the draft requires the server to fetch and check a logo before showing it, and
// the approval page does not need one to say who is asking.
type Document struct {
	ClientID                string
	ClientName              string
	ClientURI               string
	RedirectURIs            []string
	GrantTypes              []string
	TokenEndpointAuthMethod string
}

// rawDocument is the document as sent. Members whose mere presence matters are RawMessage, so a
// client_secret set to null is still caught.
type rawDocument struct {
	ClientID                 *string         `json:"client_id"`
	RedirectURIs             []string        `json:"redirect_uris"`
	GrantTypes               []string        `json:"grant_types"`
	ResponseTypes            []string        `json:"response_types"`
	TokenEndpointAuthMethod  *string         `json:"token_endpoint_auth_method"`
	TokenEndpointAuthMethods []string        `json:"token_endpoint_auth_methods_supported"`
	JWKS                     json.RawMessage `json:"jwks"`
	JWKSURI                  json.RawMessage `json:"jwks_uri"`
}

// ParseDocument validates a fetched body against the URL it was fetched from.
func ParseDocument(body []byte, clientIDURL string) (*Document, error) {
	var raw rawDocument
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&raw); err != nil {
		return nil, invalid("client metadata is not a valid JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, invalid("client metadata has content after the JSON object")
	}
	// The decode above already proved body is one JSON value that fits the struct, so this can only
	// fail for a body that is not an object, which a struct cannot decode from either.
	var members map[string]json.RawMessage
	_ = json.Unmarshal(body, &members)
	if raw.ClientID == nil || *raw.ClientID != clientIDURL {
		return nil, invalid("client metadata client_id does not match the client_id URL")
	}
	if err := checkAuthMembers(&raw, members); err != nil {
		return nil, err
	}
	redirects, err := checkRedirectURIs(raw.RedirectURIs)
	if err != nil {
		return nil, err
	}
	grants, err := filterTypes(raw.GrantTypes, supportedGrantTypes, []string{"authorization_code"}, "grant_types")
	if err != nil {
		return nil, err
	}
	if _, err := filterTypes(raw.ResponseTypes, supportedResponseTypes, supportedResponseTypes, "response_types"); err != nil {
		return nil, err
	}
	name, err := displayString(members["client_name"], "client_name")
	if err != nil {
		return nil, err
	}
	clientURI, err := displayString(members["client_uri"], "client_uri")
	if err != nil {
		return nil, err
	}
	return &Document{
		ClientID:                clientIDURL,
		ClientName:              cleanName(name),
		ClientURI:               sameHostHTTPS(clientURI, clientIDURL),
		RedirectURIs:            redirects,
		GrantTypes:              grants,
		TokenEndpointAuthMethod: authMethodNone,
	}, nil
}

// checkAuthMembers enforces the draft's rules on secrets, authentication methods and keys. The server
// authenticates a metadata-document client as a public client with "none" and PKCE, so the document
// must permit "none". It may prefer a stronger method, as ChatGPT does with private_key_jwt, which
// this server does not advertise and so does not use.
func checkAuthMembers(raw *rawDocument, members map[string]json.RawMessage) error {
	for _, k := range []string{"client_secret", "client_secret_expires_at"} {
		if _, present := members[k]; present {
			return invalid("client metadata must not contain " + k)
		}
	}
	if err := checkAuthMethod(raw); err != nil {
		return err
	}
	if raw.JWKS != nil && raw.JWKSURI != nil {
		return invalid("client metadata must not contain both jwks and jwks_uri")
	}
	return checkJWKS(raw.JWKS)
}

func checkAuthMethod(raw *rawDocument) error {
	list := raw.TokenEndpointAuthMethods
	for _, m := range list {
		if slices.Contains(secretAuthMethods, m) {
			return invalid("client metadata must not list " + m)
		}
	}
	if len(list) > 0 && !slices.Contains(list, authMethodNone) {
		return invalid("client metadata token_endpoint_auth_methods_supported must include none")
	}
	if raw.TokenEndpointAuthMethod == nil {
		return nil
	}
	preferred := *raw.TokenEndpointAuthMethod
	if slices.Contains(secretAuthMethods, preferred) {
		return invalid("client metadata must not use " + preferred)
	}
	if preferred != authMethodNone && !slices.Contains(list, authMethodNone) {
		return invalid("client metadata token_endpoint_auth_method must be none")
	}
	return nil
}

// checkJWKS refuses a key set that carries private key material.
func checkJWKS(jwks json.RawMessage) error {
	if len(jwks) == 0 {
		return nil
	}
	var set struct {
		Keys []map[string]json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(jwks, &set); err != nil {
		return invalid("client metadata jwks is not a valid key set")
	}
	for _, key := range set.Keys {
		for _, member := range privateJWKMembers {
			if _, present := key[member]; present {
				return invalid("client metadata jwks must not contain private key material")
			}
		}
	}
	return nil
}

// checkRedirectURIs requires at least one redirect URI, each passing the self-registered client rule (redirecturi.ValidateSelfRegistered). A comma is refused
// because the client table stores the list comma separated.
func checkRedirectURIs(uris []string) ([]string, error) {
	if len(uris) == 0 {
		return nil, invalid("client metadata must list redirect_uris")
	}
	if len(uris) > maxRedirectURIs {
		return nil, invalid("client metadata lists too many redirect_uris")
	}
	for _, s := range uris {
		if !usableRedirectURI(s) {
			return nil, invalid("client metadata has an unusable redirect_uri")
		}
	}
	return slices.Clone(uris), nil
}

func usableRedirectURI(s string) bool {
	if len(s) > maxFieldLength || strings.ContainsAny(s, "#, \t\r\n") {
		return false
	}
	return redirecturi.ValidateSelfRegistered(s) == nil
}

// filterTypes keeps the members of listed the server supports. An absent list gets the default; a
// list with nothing the server supports is an error.
func filterTypes(listed, supported, fallback []string, name string) ([]string, error) {
	if listed == nil {
		return slices.Clone(fallback), nil
	}
	var kept []string
	for _, t := range listed {
		if slices.Contains(supported, t) && !slices.Contains(kept, t) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		return nil, invalid("client metadata " + name + " has no value this server supports")
	}
	return kept, nil
}

// displayString reads an optional string member; any other JSON type is an error.
func displayString(v json.RawMessage, name string) (string, error) {
	if len(v) == 0 || string(v) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return "", invalid("client metadata " + name + " must be a string")
	}
	if len(s) > maxFieldLength {
		return "", invalid("client metadata " + name + " is too long")
	}
	return s, nil
}

// cleanName strips control and format characters (which includes bidirectional overrides), trims,
// and caps the length, so a name cannot disguise itself on the approval page.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > MaxNameRunes {
		s = string(r[:MaxNameRunes])
	}
	return s
}

// sameHostHTTPS keeps a client_uri the approval page can link to: https, no credentials, and on the same
// host as the client_id URL, so a document cannot put a link to somewhere else beside a trusted name.
// Anything else is dropped.
func sameHostHTTPS(s, clientIDURL string) string {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return ""
	}
	id, err := url.Parse(clientIDURL)
	if err != nil || !strings.EqualFold(u.Hostname(), id.Hostname()) {
		return ""
	}
	return s
}

// HasRedirectURI reports an exact match, except that a loopback URI may use any port at request
// time as RFC 8252 section 7.3 requires.
func (d *Document) HasRedirectURI(uri string) bool {
	for _, registered := range d.RedirectURIs {
		if redirecturi.Matches(registered, uri) {
			return true
		}
	}
	return false
}
