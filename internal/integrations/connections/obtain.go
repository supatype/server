package connections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
)

// The names a key answer uses when the definition names none: the standard OAuth ones.
const (
	defaultKeyField              = "access_token"
	defaultExpiresInField        = "expires_in"
	defaultRenewalField          = "refresh_token"
	defaultRenewalExpiresInField = "refresh_token_expires_in"
	defaultScopesField           = "scope"
)

const (
	// requestTimeout bounds one call to the outside service. A renewal holds a row lock for as long as
	// it runs, so it must not hang.
	requestTimeout = 15 * time.Second
	// maxResponseBytes caps what is read from a key answer.
	maxResponseBytes = 1 << 20
	// maxLifetime is the longest key or renewal life taken from an answer. A larger number is treated
	// as a mistake and read as no expiry, which also keeps the conversion to a duration in range.
	maxLifetime = 10 * 365 * 24 * time.Hour
)

// Errors of the calls to the outside service. None carries a key, a renewal secret or a body.
var (
	// ErrBadTenant: the tenant does not match the integration's tenantPattern.
	ErrBadTenant = errors.New("connections: tenant does not match the integration's tenantPattern")
	// ErrUnreachable: the call to the outside service did not complete.
	ErrUnreachable = errors.New("connections: the outside service could not be reached")
	// ErrBadKeyResponse: the answer carried no usable key.
	ErrBadKeyResponse = errors.New("connections: the answer carried no usable key")
)

// StatusError is a refusal from the outside service. It holds the status only, never the body.
type StatusError struct {
	Integration string
	Status      int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("connections: integration %s: the outside service answered %d", e.Integration, e.Status)
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: requestTimeout,
		// A redirect would forward the form, which carries a secret, to wherever it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ObtainOnSignIn gets a key for a tenant that just signed in with a token exchange and stores it
// sealed. The integration's exchange form is sent to its keyUrl with {tenant} and {subjectToken}
// filled in. It is the call S1's token exchange makes through its FirstSight interface; the caller
// decides how long to wait and what a failure means (the sign-in carries on, the next one retries).
func (m *Manager) ObtainOnSignIn(ctx context.Context, integration, tenant, subjectToken string) error {
	it, conn, err := m.integrationSpec(integration)
	if err != nil {
		return err
	}
	if conn.Obtain != "token-exchange" || conn.Exchange == nil || conn.KeyURL == "" {
		return fmt.Errorf("%w: integration %s does not obtain a key by token exchange", ErrNotConfigured, integration)
	}
	if err := checkTenant(it, tenant); err != nil {
		return err
	}
	target, err := spec.Expand(conn.KeyURL, map[string]string{spec.VarTenant: tenant})
	if err != nil {
		return fmt.Errorf("integration %s keyUrl: %w", integration, err)
	}
	form, err := m.fillForm(conn.Exchange.Form, map[string]string{
		spec.VarTenant: tenant, spec.VarSubjectToken: subjectToken,
	})
	if err != nil {
		return fmt.Errorf("integration %s exchange form: %w", integration, err)
	}
	status, body, err := m.postForm(ctx, target, form)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		m.log.WithFields(logFields(integration, tenant, status)).Warn("obtaining a key was refused")
		return &StatusError{Integration: integration, Status: status}
	}
	got, err := parseIssued(body, conn.Response, m.now())
	if err != nil {
		return fmt.Errorf("integration %s: %w", integration, err)
	}
	if _, err := m.Save(ctx, SaveRequest{
		Integration: integration, Tenant: tenant, KeyKind: conn.Obtain, Scopes: got.Scopes,
		Key: got.Key, Renewal: got.Renewal, KeyExpiresAt: got.ExpiresAt, RenewalExpiresAt: got.RenewalExpiresAt,
	}); err != nil {
		return err
	}
	m.log.WithFields(logFields(integration, tenant, status)).Info("obtained a connection key")
	return nil
}

func (m *Manager) integrationSpec(integration string) (spec.Integration, spec.Connection, error) {
	set := m.set()
	if set == nil {
		return spec.Integration{}, spec.Connection{}, ErrNotConfigured
	}
	it, ok := set.Integration(integration)
	if !ok || it.Connection == nil {
		return spec.Integration{}, spec.Connection{}, ErrNotConfigured
	}
	return it, *it.Connection, nil
}

// checkTenant holds a tenant to the integration's pattern before it is put in a URL. The sign-in
// already checked it; this keeps the rule next to the place that builds the address, and the tenant
// of a stored row passes through here too.
func checkTenant(it spec.Integration, tenant string) error {
	if it.TenantPattern == "" {
		return nil
	}
	re, err := regexp.Compile("^(?:" + it.TenantPattern + ")$")
	if err != nil {
		return fmt.Errorf("integration %s tenantPattern: %w", it.Name, err)
	}
	if !re.MatchString(tenant) {
		return ErrBadTenant
	}
	return nil
}

// fillForm turns a definition's form into the fields to send. A literal has its placeholders filled;
// a secret is read from the environment and sent as it is, never scanned for placeholders.
func (m *Manager) fillForm(in map[string]spec.Value, vars map[string]string) (url.Values, error) {
	out := url.Values{}
	for name, v := range in {
		if v.Secret != nil {
			val, err := v.Resolve(m.secrets)
			if err != nil {
				return nil, err
			}
			out.Set(name, val)
			continue
		}
		val, err := spec.Expand(v.Literal, vars)
		if err != nil {
			return nil, err
		}
		out.Set(name, val)
	}
	return out, nil
}

// postForm sends a form and returns the status and at most maxResponseBytes of the body. A transport
// failure is ErrUnreachable with the cause dropped: it can carry the address and nothing useful.
func (m *Manager) postForm(ctx context.Context, target string, form url.Values) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, ErrUnreachable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := m.client.Do(req)
	if err != nil {
		return 0, nil, ErrUnreachable
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return 0, nil, ErrUnreachable
	}
	return resp.StatusCode, body, nil
}

// issued is what a key answer carried.
type issued struct {
	Key              string
	Renewal          string
	ExpiresAt        *time.Time
	RenewalExpiresAt *time.Time
	Scopes           []string
}

func orField(name, fallback string) string {
	if name == "" {
		return fallback
	}
	return name
}

// parseIssued reads a key answer with the definition's field names, or the standard OAuth ones where
// it names none. A key is required; everything else is optional.
func parseIssued(body []byte, paths spec.ResponsePaths, now time.Time) (issued, error) {
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return issued{}, ErrBadKeyResponse
	}
	var out issued
	if s, ok := stringAt(doc, orField(paths.Key, defaultKeyField)); ok {
		out.Key = s
	}
	if out.Key == "" {
		return issued{}, ErrBadKeyResponse
	}
	out.Renewal, _ = stringAt(doc, orField(paths.Renewal, defaultRenewalField))
	out.ExpiresAt = lifetimeAt(doc, orField(paths.ExpiresIn, defaultExpiresInField), now)
	if out.Renewal != "" {
		out.RenewalExpiresAt = lifetimeAt(doc, orField(paths.RenewalExpiresIn, defaultRenewalExpiresInField), now)
	}
	out.Scopes = scopesAt(doc, orField(paths.Scopes, defaultScopesField))
	return out, nil
}

func stringAt(doc any, path string) (string, bool) {
	v, ok := spec.Get(doc, path)
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// lifetimeAt reads a number of seconds, as a number or a numeric string, and returns now plus that.
// A missing, non-numeric, non-positive or absurdly large value means no expiry is known.
func lifetimeAt(doc any, path string, now time.Time) *time.Time {
	v, ok := spec.Get(doc, path)
	if !ok {
		return nil
	}
	var secs float64
	switch n := v.(type) {
	case float64:
		secs = n
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil {
			return nil
		}
		secs = f
	default:
		return nil
	}
	if math.IsNaN(secs) || secs <= 0 || secs > maxLifetime.Seconds() {
		return nil
	}
	at := now.Add(time.Duration(secs * float64(time.Second)))
	return &at
}

// scopesAt reads scopes from a space or comma separated string, or a list of strings.
func scopesAt(doc any, path string) []string {
	v, ok := spec.Get(doc, path)
	if !ok {
		return nil
	}
	switch s := v.(type) {
	case string:
		return strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == ',' })
	case []any:
		var out []string
		for _, item := range s {
			if str, ok := item.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}
