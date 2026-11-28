package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Where a data call goes on the gateway. Everything but the preview API goes
// through the Studio proxy, the one place that checks the caller's Studio role,
// applies the acting mode and audits elevated use, so hooks and field masks
// apply to an agent as they do to a person in Studio.
const (
	studioProxyRest = "/studio/proxy/rest/v1/"
	previewPath     = "/admin/preview-links"
	// rpcSchema is where the publishing functions live. PostgREST resolves a
	// function against the default schema unless told otherwise.
	rpcSchema = "supatype"
	// draftSchema is the PostgREST schema that shows a model's draft rows.
	draftSchema = "draft"
	// maxErrorBody is how much of a gateway error is passed on to the agent.
	maxErrorBody = 2048
)

var errNoUpstream = errors.New("this service has no gateway to send data calls to")

// gateway is one tool call's channel to the project's gateway: the caller's own
// token and the acting mode their role resolved to.
type gateway struct {
	up     Upstream
	caller Caller
	mode   string
}

func (ts toolSet) gateway(c Caller, mode string) (gateway, error) {
	if ts.upstream == nil {
		return gateway{}, errNoUpstream
	}
	return gateway{up: ts.upstream, caller: c, mode: mode}, nil
}

// resolveModel finds the model a tool was asked about. The error for a model
// that does not exist says where the names come from, so the agent can recover.
func (ts toolSet) resolveModel(ctx context.Context, c Caller, name string) (ModelDetail, error) {
	m, err := ts.schema.Model(ctx, c, name)
	if errors.Is(err, ErrModelNotFound) {
		return ModelDetail{}, fmt.Errorf("unknown model %q: list_models returns the model names", name)
	}
	return m, err
}

// send makes one call and turns a non-2xx answer into an error carrying what the
// gateway said.
func (g gateway) send(ctx context.Context, method, path string, body []byte, h http.Header) (UpstreamResponse, error) {
	resp, err := g.up.Do(ctx, UpstreamRequest{
		Gateway: g.caller.Gateway, TenantHeaders: g.caller.TenantHeaders,
		Token: g.caller.Token, ActingMode: g.mode,
		Method: method, Path: path, Body: body, Header: h,
	})
	if err != nil {
		if down := gatewayDown(err); down != nil {
			return resp, down
		}
		return resp, errors.New(redact(err.Error(), g.caller.Token))
	}
	if resp.Status < 200 || resp.Status > 299 {
		return resp, errors.New(redact(fmt.Sprintf("the gateway answered %d %s: %s",
			resp.Status, http.StatusText(resp.Status), trimBody(resp.Body)), g.caller.Token))
	}
	return resp, nil
}

func trimBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) <= maxErrorBody {
		return s
	}
	cut := maxErrorBody
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "... (truncated)"
}

// table calls PostgREST on a table of the public schema.
func (g gateway) table(ctx context.Context, method, table string, q url.Values, body []byte, h http.Header) (UpstreamResponse, error) {
	path := studioProxyRest + url.PathEscape(table)
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	return g.send(ctx, method, path, body, h)
}

// rpc calls one of the publishing functions in the supatype schema.
func (g gateway) rpc(ctx context.Context, fn string, params any) (UpstreamResponse, error) {
	body, err := json.Marshal(params)
	if err != nil {
		return UpstreamResponse{}, fmt.Errorf("encode %s arguments: %w", fn, err)
	}
	return g.send(ctx, http.MethodPost, studioProxyRest+"rpc/"+fn, body, http.Header{"Content-Profile": {rpcSchema}})
}

// direct calls a gateway route that is not the Studio proxy and takes the
// caller's token on its own, so no acting mode is sent.
func (g gateway) direct(ctx context.Context, method, path string, params any) (UpstreamResponse, error) {
	body, err := json.Marshal(params)
	if err != nil {
		return UpstreamResponse{}, fmt.Errorf("encode the request: %w", err)
	}
	g.mode = ""
	return g.send(ctx, method, path, body, nil)
}

// readHeaders are the headers for a read of the live table or, with draft, of
// the draft view.
func readHeaders(draft bool) http.Header {
	h := http.Header{}
	if draft {
		h.Set("Accept-Profile", draftSchema)
	}
	return h
}

// returnRows asks PostgREST to send back the rows a write touched.
func returnRows() http.Header { return http.Header{"Prefer": {"return=representation"}} }

// rowsOf reads a PostgREST answer as a list of rows.
func rowsOf(body []byte) ([]json.RawMessage, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("the gateway's answer was not a list of rows: %w", err)
	}
	return rows, nil
}

var errNoSuchRecord = errors.New("no record with that id")

// oneRow reads an answer that must hold exactly the one record asked for.
func oneRow(body []byte) (json.RawMessage, error) {
	rows, err := rowsOf(body)
	if err != nil {
		return nil, err
	}
	switch len(rows) {
	case 0:
		return nil, errNoSuchRecord
	case 1:
		return rows[0], nil
	}
	return nil, fmt.Errorf("expected one record and the gateway sent %d", len(rows))
}
