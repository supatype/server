package appmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

// The gateway's app MCP routes (contract section 4) and where data goes.
const (
	verifyPath = "/app-mcp/auth/verify"
	modelsPath = "/app-mcp/models"
	keyPath    = "/app-mcp/auth/key"
	restPrefix = "/rest/v1/"
	// bulkPrefix is where a _bulk call is posted, followed by the table.
	bulkPrefix = "/app-mcp/bulk/"
	// publishFn is the function a versioned model's publish tool calls, and publishProfile the schema it lives in.
	publishFn      = "publish"
	publishProfile = "supatype"
)

// Scopes (contract section 1). A token with neither is treated as mcp:read.
const (
	ScopeRead  = "mcp:read"
	ScopeWrite = "mcp:write"
)

// What the gateway's answers can come to besides a verified caller.
var (
	// ErrAppMCPOff is the gateway saying the app MCP is not on for this project.
	ErrAppMCPOff = errors.New("app_mcp_off: the app MCP is off for this project")
)

// gatewayError is a data call the gateway refused or failed.
type gatewayError struct {
	Status int
	Msg    string
	// NoTurn is true when the gateway's line refused the call, which then never ran.
	NoTurn bool
}

func (e *gatewayError) Error() string { return e.Msg }

// verifyAnswer is the part of the gateway's /app-mcp/auth/verify answer this service reads.
type verifyAnswer struct {
	Sub      string   `json:"sub"`
	Email    string   `json:"email"`
	ClientID string   `json:"client_id"`
	Scopes   []string `json:"scopes"`
}

// gatewayClient makes the app MCP's calls to a project's gateway. verify is for the short checks
// that run before every request, data for everything a tool does. Both prove each call with the
// gateway key (HTTPUpstream.Keys).
type gatewayClient struct {
	verify mcpserver.Upstream
	data   mcpserver.Upstream
	// lineWait is how long data's timeout allows a call to wait for its turn, on top of the work.
	lineWait time.Duration
}

// Verify has the gateway check the token (signature, audience, issuer, expiry, live session) and
// returns the caller it admitted. It is a mcpserver.CallerVerifier.
func (g gatewayClient) Verify(ctx context.Context, id mcpserver.Identity) (mcpserver.Caller, error) {
	resp, err := g.verify.Do(ctx, mcpserver.UpstreamRequest{
		Gateway: id.Gateway, TenantHeaders: id.TenantHeaders, Token: id.Token, Method: http.MethodGet, Path: verifyPath,
	})
	if err := gatewayFailure(err, id.Token); err != nil {
		return mcpserver.Caller{}, err
	}
	switch resp.Status {
	case http.StatusOK:
		return callerFrom(id, resp.Body)
	case http.StatusUnauthorized:
		return mcpserver.Caller{}, mcpserver.ErrTokenRefused
	case http.StatusNotFound:
		if isOff(resp.Body) {
			return mcpserver.Caller{}, ErrAppMCPOff
		}
	}
	return mcpserver.Caller{}, fmt.Errorf("%w: it answered %d", mcpserver.ErrGatewayUnavailable, resp.Status)
}

// gatewayFailure turns a failed call into the error the endpoint answers with: the bare paused or
// unreachable error when it is one, else the gateway being unavailable. Nil when there was no error.
func gatewayFailure(err error, token string) error {
	if err == nil {
		return nil
	}
	if down := mcpserver.GatewayDown(err); down != nil {
		return down
	}
	return fmt.Errorf("%w: %s", mcpserver.ErrGatewayUnavailable, mcpserver.Redact(err.Error(), token))
}

func isOff(body []byte) bool {
	var e struct {
		Error string `json:"error"`
	}
	return json.Unmarshal(body, &e) == nil && e.Error == "app_mcp_off"
}

// callerFrom reads the gateway's 200. The scopes are taken as the gateway gave them.
func callerFrom(id mcpserver.Identity, body []byte) (mcpserver.Caller, error) {
	var a verifyAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		return mcpserver.Caller{}, fmt.Errorf("%w: unreadable answer", mcpserver.ErrGatewayUnavailable)
	}
	if a.Sub != id.Sub {
		return mcpserver.Caller{}, fmt.Errorf("%w: the gateway verified a different subject", mcpserver.ErrTokenRefused)
	}
	if a.ClientID != "" {
		id.ClientID = a.ClientID
	}
	return mcpserver.Caller{
		Identity: id, Role: "app_user", Perms: permsFor(a.Scopes), Email: a.Email, Scopes: a.Scopes,
	}, nil
}

// permsFor reads the scopes: write tools need mcp:write, and a token with neither scope is
// read only.
func permsFor(scopes []string) studioauth.StudioPermissions {
	var read, write bool
	for _, s := range scopes {
		read, write = read || s == ScopeRead, write || s == ScopeWrite
	}
	if !read && !write {
		read = true
	}
	return studioauth.StudioPermissions{Read: read, Write: write}
}

// manifest reads what the app MCP serves, as the caller. It uses the data upstream, whose body cap
// fits a project with many models, where the verify upstream is capped small.
func (g gatewayClient) manifest(ctx context.Context, c mcpserver.Caller) (Manifest, error) {
	resp, err := g.data.Do(ctx, mcpserver.UpstreamRequest{
		Gateway: c.Gateway, TenantHeaders: c.TenantHeaders, Token: c.Token, Method: http.MethodGet, Path: modelsPath,
	})
	if err := gatewayFailure(err, c.Token); err != nil {
		return Manifest{}, err
	}
	switch {
	case resp.Status == http.StatusOK:
		var mf Manifest
		if err := json.Unmarshal(resp.Body, &mf); err != nil {
			return Manifest{}, fmt.Errorf("%w: unreadable models", mcpserver.ErrGatewayUnavailable)
		}
		return mf, nil
	case resp.Status == http.StatusNotFound && isOff(resp.Body):
		return Manifest{}, ErrAppMCPOff
	case resp.Status == http.StatusUnauthorized:
		return Manifest{}, mcpserver.ErrTokenRefused
	}
	return Manifest{}, fmt.Errorf("%w: the models answered %d", mcpserver.ErrGatewayUnavailable, resp.Status)
}

// rest makes one data call on a table as the caller: their own bearer and the proof, never
// anything broader. A schema other than public is named in the PostgREST profile headers.
func (g gatewayClient) rest(ctx context.Context, c mcpserver.Caller, m Model, call restCall) (mcpserver.UpstreamResponse, error) {
	path := restPrefix + url.PathEscape(m.Table)
	if call.fn != "" {
		path = restPrefix + "rpc/" + call.fn
	}
	if len(call.query) > 0 {
		path += "?" + call.query.Encode()
	}
	h := call.header.Clone()
	if h == nil {
		h = http.Header{}
	}
	if call.fn == "" && m.Schema != "" && m.Schema != "public" {
		h.Set(profileHeader(call.method), m.Schema)
	}
	return g.send(ctx, c, call.method, path, call.body, h)
}

func profileHeader(method string) string {
	if method == http.MethodGet {
		return "Accept-Profile"
	}
	return "Content-Profile"
}

// restCall is one data call: a table request, or a function when fn is set.
type restCall struct {
	method string
	query  url.Values
	body   []byte
	header http.Header
	fn     string
}

// headerSlack keeps a call that had its room at once from being a second short: the header has whole seconds.
const headerSlack = 50 * time.Millisecond

func (g gatewayClient) send(ctx context.Context, c mcpserver.Caller, method, path string, body []byte, h http.Header) (mcpserver.UpstreamResponse, error) {
	if seconds := int((g.lineWait + headerSlack) / time.Second); seconds > 0 {
		if h = h.Clone(); h == nil {
			h = http.Header{}
		}
		h.Set(proxy.AppMCPLineWaitHeader, strconv.Itoa(seconds))
	}
	resp, err := g.data.Do(ctx, mcpserver.UpstreamRequest{
		Gateway: c.Gateway, TenantHeaders: c.TenantHeaders, Token: c.Token, Method: method, Path: path, Body: body, Header: h,
	})
	if err != nil {
		if down := mcpserver.GatewayDown(err); down != nil {
			return resp, down
		}
		return resp, errors.New(mcpserver.Redact(err.Error(), c.Token))
	}
	if resp.Status < 200 || resp.Status > 299 {
		return resp, refusal(resp, c.Token)
	}
	return resp, nil
}

// customToolTimeout is what a custom tool's timeout says: a function runs outside the transaction that
// rolls a SQL or bulk write back, so it may already have written records.
const customToolTimeout = "the tool took too long and was stopped, and it may already have written records: check before retrying"

// refusalText says what each code of the gateway's refusals means, in words an agent can act on.
// A code not listed falls back to the status and the gateway's own body.
var refusalText = map[string]string{
	"not_exposed":           "this is not exposed over the app MCP",
	"invalid_body":          "the gateway did not accept the request body",
	"invalid_query":         "the gateway did not accept the query",
	"invalid_token":         "the connection is no longer valid: sign in again",
	"session_unavailable":   "the gateway could not check the session just now, try again shortly",
	"forbidden":             "your role may not call this tool, or the app's access rules do not let you write this record, so nothing was written",
	"timeout":               "the tool took too long and was stopped, and a write was rolled back so nothing was written",
	"busy":                  "the database is busy just now, try again shortly",
	"tx_path_unavailable":   "this tool cannot run on this server just now",
	"function_not_found":    "the function behind this tool is not deployed",
	"functions_unavailable": "functions are not running for this project",
	"upstream_unavailable":  "the function behind this tool did not answer",
	"tool_misconfigured":    "this tool is not set up correctly: tell the app's developer",
	"duplicate_key":         "two records in the call have the same key",
	"not_found":             "no record matched under this parent: a key that is not one of its own is refused, so nothing was written",
	"too_many":              "the call holds too many records, so nothing was written",
	"conflict":              "a record conflicts with one that already exists, so nothing was written",
	"changed":               "a record was created or removed by someone else while this call ran, so nothing was written: send the call again",
	"invalid_record":        "the database refused a record, so nothing was written",
	"hook_unavailable":      "a hook for this table could not be reached, so nothing was written",
	"hook_invalid":          "a hook for this table answered with something that could not be applied, so nothing was written",
}

// gatewayRefusal is the body of a refusal, as far as this service reads it.
type gatewayRefusal struct {
	Error      string `json:"error"`
	Column     string `json:"column"`
	Path       string `json:"path"`
	Key        string `json:"key"`
	Max        int    `json:"max"`
	Constraint string `json:"constraint"`
	Message    string `json:"message"`
	HookRan    bool   `json:"before_hook_ran"`
}

// text is the refusal in words, and false for a code this service does not know.
func (e gatewayRefusal) text() (string, bool) {
	if text, ok := toolRefusal(e.Error, e.Path, e.Message); ok {
		return fmt.Sprintf("%s [%s]", text, e.Error), true
	}
	text, ok := refusalText[e.Error]
	if !ok {
		return "", false
	}
	if e.Column != "" {
		text += fmt.Sprintf(" (field %q)", e.Column)
	}
	if e.Key != "" {
		text += fmt.Sprintf(" (record %q)", e.Key)
	}
	if e.Path != "" {
		text += fmt.Sprintf(" at %s", e.Path)
	}
	if e.Max > 0 {
		text += fmt.Sprintf(" (at most %d)", e.Max)
	}
	if e.Constraint != "" {
		text += fmt.Sprintf(" (constraint %q)", e.Constraint)
	}
	if e.Message != "" {
		text += ": " + e.Message
	}
	return fmt.Sprintf("%s [%s]", text, e.Error), true
}

// scopeText is what a call that needs the write scope is told.
func (e gatewayRefusal) scopeText() string {
	text := "this connection can only read: writing needs the mcp:write scope, so sign in again and approve write access"
	if e.HookRan {
		text += ". " + e.Message
	}
	return text
}

// refusal says what the gateway did not allow.
func refusal(resp mcpserver.UpstreamResponse, token string) *gatewayError {
	if resp.Header.Get(proxy.AppMCPLineRefusedHeader) != "" {
		return &gatewayError{Status: resp.Status, Msg: mcpserver.Redact(noTurnText(resp), token), NoTurn: true}
	}
	var e gatewayRefusal
	readable := json.Unmarshal(resp.Body, &e) == nil
	msg, known := e.text()
	switch {
	case resp.Status == http.StatusForbidden && strings.Contains(resp.Header.Get("WWW-Authenticate"), "insufficient_scope"):
		msg = e.scopeText()
	case !readable || !known:
		msg = fmt.Sprintf("the gateway answered %d %s: %s", resp.Status, http.StatusText(resp.Status), mcpserver.TrimBody(resp.Body))
	}
	return &gatewayError{Status: resp.Status, Msg: mcpserver.Redact(msg, token)}
}

// functionFailure is a function tool's own error, in the function's words.
func functionFailure(resp mcpserver.UpstreamResponse, token string) *gatewayError {
	msg := functionErrorText(resp.Body)
	if msg == "" {
		msg = fmt.Sprintf("the function answered %d %s with no error text", resp.Status, http.StatusText(resp.Status))
	}
	// Redacted before it is cut, so no part of the token is left at the cut.
	return &gatewayError{Status: resp.Status, Msg: mcpserver.TrimBody([]byte(mcpserver.Redact(msg, token)))}
}

// functionErrorText is the text of a function's error answer: {"error":"text"},
// {"error":{"message":"text"}}, {"message":"text"}, else the whole body.
func functionErrorText(body []byte) string {
	var e struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil {
		var text string
		var object struct {
			Message string `json:"message"`
		}
		switch {
		case json.Unmarshal(e.Error, &text) == nil && text != "":
			return text
		case json.Unmarshal(e.Error, &object) == nil && object.Message != "":
			return object.Message
		case e.Message != "":
			return e.Message
		}
	}
	return strings.TrimSpace(string(body))
}

// noTurnText says that the gateway's line refused the call, why (the gateway's sentence, which carries the
// number) and when to send it again. Only an answer the gateway marked as its own refusal is worded so.
func noTurnText(resp mcpserver.UpstreamResponse) string {
	var e struct {
		Message       string `json:"message"`
		BeforeHookRan bool   `json:"before_hook_ran"`
	}
	_ = json.Unmarshal(resp.Body, &e) // a body that is not the gateway's leaves the sentence without its reason
	text := "this call did not run, so nothing was read or written: " + e.Message
	if e.BeforeHookRan {
		// The message says that the hook would run again, so it is not for this text to say to send it again.
		return "nothing was written by this call: " + e.Message + " [" + proxy.CodeTooManyCalls + "]"
	}
	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
		unit := "seconds"
		if seconds == 1 {
			unit = "second"
		}
		text += fmt.Sprintf(". Wait about %d %s, then send the same call again", seconds, unit)
	}
	return text + " [" + proxy.CodeTooManyCalls + "]"
}

// toolPath is the gateway route a custom tool is called on, below the tool's name.
const toolPath = "/app-mcp/tools/"

// outputCutHeader is how the gateway says it left rows off an answer to fit the tool's cap.
const outputCutHeader = "X-Supatype-Output-Cut"

// toolReply is what the gateway answered a custom tool call with.
type toolReply struct {
	body []byte
	cut  bool
}

// timedOut reports the gateway's 504 timeout answer.
func timedOut(resp mcpserver.UpstreamResponse) bool {
	if resp.Status != http.StatusGatewayTimeout {
		return false
	}
	var e gatewayRefusal
	return json.Unmarshal(resp.Body, &e) == nil && e.Error == "timeout"
}

// tool calls a custom tool as the caller: the gateway checks the caller's access, validates the
// arguments and runs the tool, and answers with what it returned.
func (g gatewayClient) tool(ctx context.Context, c mcpserver.Caller, name string, body []byte) (toolReply, error) {
	resp, err := g.send(ctx, c, http.MethodPost, toolPath+url.PathEscape(name), body, http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		if resp.Header.Get(proxy.AppMCPFunctionAnswerHeader) != "" {
			return toolReply{}, functionFailure(resp, c.Token)
		}
		if timedOut(resp) {
			return toolReply{}, &gatewayError{Status: resp.Status, Msg: customToolTimeout + " [timeout]"}
		}
		return toolReply{}, err
	}
	return toolReply{body: resp.Body, cut: resp.Header.Get(outputCutHeader) != ""}, nil
}

// toolRefusal words the refusals only a custom tool gives: the arguments were not valid, or the tool's
// SQL failed. The gateway sends a database error's primary message and never the SQL.
func toolRefusal(code, path, message string) (string, bool) {
	switch code {
	case "invalid_input":
		text := "the arguments are not valid"
		if path != "" {
			text += " at " + path
		}
		if message != "" {
			text += ": " + message
		}
		return text, true
	case "tool_failed":
		return "the tool failed: " + message, true
	}
	return "", false
}
