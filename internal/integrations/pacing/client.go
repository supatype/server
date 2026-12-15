package pacing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/spec"
)

// maxResponseBytes bounds what one call reads back.
const maxResponseBytes = 8 << 20

// callTimeout bounds one call when the caller gave no client of its own.
const callTimeout = 30 * time.Second

const (
	defaultApplyHeader = "Authorization"
	defaultApplyFormat = "Bearer {key}"
	styleBackOff       = "back-off"
)

// Keys is what the client needs to call a service: the key to use now for a tenant.
type Keys interface {
	Current(ctx context.Context, integration, tenant string) (connections.Key, error)
}

// Response is what the outside service answered.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	// Waited is how long the client held the call back to stay inside the budget.
	Waited time.Duration
}

// Client calls an outside service the way an integration's connection says to: base URL, key header
// and budget all come from the definition. It waits when the tenant's budget is spent and learns the
// budget from every answer.
type Client struct {
	keys    Keys
	set     func() *spec.Set
	hc      *http.Client
	budgets *Budgets
	log     *logrus.Entry
	warned  sync.Map
}

// NewClient wires a client. set is read on every call, never held. hc may be nil.
func NewClient(keys Keys, set func() *spec.Set, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: callTimeout}
	}
	return &Client{
		keys: keys, set: set, hc: hc,
		budgets: NewBudgets(nil),
		log:     logrus.WithField("component", "integrations"),
	}
}

// Budgets is the in-memory budget the client keeps. The hand-out route reads it.
func (c *Client) Budgets() *Budgets { return c.budgets }

// Do sends req for a tenant. vars fills the request's templates; {tenant} is always set from the
// tenant argument. A response with any status is returned; only a failure to send or read is an
// error. Neither the key nor any header is put in an error or a log line.
func (c *Client) Do(ctx context.Context, integration, tenant string, req spec.RequestSpec, vars map[string]string) (*Response, error) {
	conn, err := c.connection(integration)
	if err != nil {
		return nil, err
	}
	waited, err := c.wait(ctx, integration, tenant)
	if err != nil {
		return nil, err
	}
	key, err := c.keys.Current(ctx, integration, tenant)
	if err != nil {
		return nil, err
	}
	httpReq, err := buildRequest(ctx, conn, key, tenant, req, vars)
	if err != nil {
		return nil, fmt.Errorf("integration %s: %w", integration, err)
	}
	res, err := c.send(httpReq, integration, tenant, conn)
	if err != nil {
		return nil, err
	}
	res.Waited = waited
	return res, nil
}

func (c *Client) connection(integration string) (spec.Connection, error) {
	it, ok := c.set().Integration(integration)
	if !ok || it.Connection == nil {
		return spec.Connection{}, connections.ErrNotConfigured
	}
	return *it.Connection, nil
}

func (c *Client) wait(ctx context.Context, integration, tenant string) (time.Duration, error) {
	d := c.budgets.Wait(integration, tenant, 1)
	if d <= 0 {
		return 0, nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-timer.C:
		return d, nil
	}
}

func buildRequest(ctx context.Context, conn spec.Connection, key connections.Key, tenant string, req spec.RequestSpec, vars map[string]string) (*http.Request, error) {
	all := map[string]string{spec.VarTenant: tenant}
	for k, v := range vars {
		all[k] = v
	}
	base, err := spec.Expand(conn.BaseURL, all)
	if err != nil {
		return nil, err
	}
	path, err := spec.Expand(req.Path, all)
	if err != nil {
		return nil, err
	}
	body, err := requestBody(req, all)
	if err != nil {
		return nil, err
	}
	method := strings.ToUpper(req.Method)
	if method != http.MethodGet && method != http.MethodPost {
		return nil, fmt.Errorf("method %q is not allowed", req.Method)
	}
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	hr, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, body)
	if err != nil {
		return nil, errors.New("request address is not valid")
	}
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	if err := applyKey(hr, conn.Apply, key.Value); err != nil {
		return nil, err
	}
	return hr, nil
}

func requestBody(req spec.RequestSpec, vars map[string]string) (io.Reader, error) {
	if req.GraphQL == "" {
		if len(req.Body) == 0 {
			return nil, nil
		}
		return bytes.NewReader(req.Body), nil
	}
	variables, err := fillVariables(req.Variables, vars)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(struct {
		Query     string                     `json:"query"`
		Variables map[string]json.RawMessage `json:"variables,omitempty"`
	}{req.GraphQL, variables})
	if err != nil {
		return nil, errors.New("request variables are not valid JSON")
	}
	return bytes.NewReader(raw), nil
}

// variablePlaceholder is one {name} inside a GraphQL variable's string value.
var variablePlaceholder = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// fillVariables puts the call's values into the placeholders of the GraphQL variables, as the path
// already has them: a refetch declares `id: "gid://.../{id}"`, and without this the outside service
// was sent the placeholder itself. Only a name the call has a value for is replaced, so a string the
// outside service reads braces in is left alone. Each value is decoded and encoded again, so a
// filled value is always valid JSON, quotes and all.
func fillVariables(in map[string]json.RawMessage, vars map[string]string) (map[string]json.RawMessage, error) {
	if len(in) == 0 {
		return in, nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for name, raw := range in {
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			return nil, errors.New("request variables are not valid JSON")
		}
		filled, err := json.Marshal(fillStrings(v, vars))
		if err != nil {
			return nil, errors.New("request variables are not valid JSON")
		}
		out[name] = filled
	}
	return out, nil
}

// fillStrings fills the placeholders of every string inside a decoded JSON value.
func fillStrings(v any, vars map[string]string) any {
	switch t := v.(type) {
	case string:
		return variablePlaceholder.ReplaceAllStringFunc(t, func(m string) string {
			if val, ok := vars[m[1:len(m)-1]]; ok {
				return val
			}
			return m
		})
	case []any:
		for i := range t {
			t[i] = fillStrings(t[i], vars)
		}
	case map[string]any:
		for k, x := range t {
			t[k] = fillStrings(x, vars)
		}
	}
	return v
}

func applyKey(hr *http.Request, ap spec.Apply, key string) error {
	header, format := ap.Header, ap.Format
	if header == "" {
		header = defaultApplyHeader
	}
	if format == "" {
		format = defaultApplyFormat
	}
	value, err := spec.Expand(format, map[string]string{spec.VarKey: key})
	if err != nil {
		return errors.New("apply format is not valid")
	}
	hr.Header.Set(header, value)
	return nil
}

func (c *Client) send(hr *http.Request, integration, tenant string, conn spec.Connection) (*Response, error) {
	resp, err := c.hc.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("integration %s: call failed: %w", integration, unwrapURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("integration %s: reading the answer failed: %w", integration, unwrapURLError(err))
	}
	c.learn(integration, tenant, conn.Budget, resp.Header, raw)
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: raw}, nil
}

// unwrapURLError drops the request address from a transport error, so an error line never carries a
// URL that could hold a tenant name or a query value.
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err
	}
	return err
}

func (c *Client) learn(integration, tenant string, bud *spec.Budget, h http.Header, raw []byte) {
	if bud == nil {
		return
	}
	now := c.budgets.now()
	var (
		r  Reading
		ok bool
	)
	switch bud.Style {
	case "headers":
		r, ok = FromHeaders(*bud, h, now)
	case "body":
		var decoded any
		if json.Unmarshal(raw, &decoded) == nil {
			r, ok = FromBody(*bud, decoded, now)
		}
	case styleBackOff:
		if _, seen := c.warned.LoadOrStore(integration, true); !seen {
			c.log.Infof("integration %s: %s is not available in this server", integration, styleBackOff)
		}
	}
	if ok {
		c.budgets.Record(integration, tenant, r)
	}
}
