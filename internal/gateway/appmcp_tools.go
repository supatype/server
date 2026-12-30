package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/serviceswitch"
	"github.com/supatype/server/internal/studioauth"
	"github.com/supatype/server/internal/txwrite"
	"github.com/supatype/server/internal/utilities"
)

// Custom tools (Phase-15.6 phase 3, spec 7.1): POST /app-mcp/tools/{name}. The route is the app MCP's
// own, so it is reached with the MCP's proof and a verified app bearer, like /app-mcp/models.

const (
	// mcpToolHeader names the custom tool a function is being called for.
	mcpToolHeader = "X-Supatype-Mcp-Tool"
	// mcpHeaderPrefix starts every header the gateway sets to say a call came through the app MCP. A
	// caller can set none of them: the audience guard drops them from every request.
	mcpHeaderPrefix = "X-Supatype-Mcp-"
	// outputCutHeader tells the MCP that rows were left off to fit max_output_bytes.
	outputCutHeader = "X-Supatype-Output-Cut"
	// toolFunctionTimeout is how long a function tool may take: the same budget as a bulk or SQL tool call
	// (txwrite.DefaultBudget().Total), which ends before the MCP's 15s data timeout. A longer one lets the
	// agent give up and retry while the first run is still going, so a writing tool can apply twice (review M4).
	toolFunctionTimeout = 13 * time.Second
	// sqlToolSchema is the one schema a SQL tool's function may live in.
	sqlToolSchema = "supatype_mcp"
)

func buildAppMCPTool(d *Deps) http.Handler { return d.appMCP().callerHandler(respondTool) }

// stripMCPMarkers removes what only the gateway may say about a call: that it came through the app MCP,
// by which client, and for which tool. The MCP's own proof is kept for the guard to verify next, which then
// drops it from every request that has no use for it (dropProofUnlessConsumed).
func stripMCPMarkers(h http.Header) {
	h.Del(viaHeader)
	for name := range h {
		canonical := http.CanonicalHeaderKey(name)
		if strings.HasPrefix(canonical, mcpHeaderPrefix) && canonical != http.CanonicalHeaderKey(mcpproof.Header) {
			h.Del(name)
		}
	}
}

// respondTool runs the seven steps of spec 7.1. Each refusal answers before the next step runs, so a
// call refused at the access rule has not been read, minted for or run.
func respondTool(w http.ResponseWriter, a *appMCP, c appCaller, r *http.Request) {
	call, ok := a.readTool(w, c, r)
	if !ok {
		return
	}
	lane := a.toolLane(call.tool)
	again := func() bool {
		if !a.stillAdmitted(w, r) {
			return false
		}
		if call, ok = a.readTool(w, c, r); !ok {
			return false
		}
		if a.toolLane(call.tool) != lane {
			writeAppRefusal(w, changedWhileWaiting())
			return false
		}
		return true
	}
	a.inTurn(w, r, turnAsk{lane: lane, visitor: visitor{sub: c.sub}, wait: waitLeft(r), again: again}, func(w http.ResponseWriter, r *http.Request) {
		call.req = r
		a.runTool(w, call)
	})
}

// readTool is the call once it has passed steps 1 to 4. It answers the refusal itself.
func (a *appMCP) readTool(w http.ResponseWriter, c appCaller, r *http.Request) (toolCall, bool) {
	tool, ok := a.admitTool(w, c, r)
	if !ok {
		return toolCall{}, false
	}
	args, body, ok := a.readToolInput(w, r, tool)
	return toolCall{tool: tool, caller: c, args: args, body: body, req: r}, ok
}

// runTool mints the call's token and runs what is behind the tool.
func (a *appMCP) runTool(w http.ResponseWriter, call toolCall) {
	var err error
	if call.token, err = a.mintToolToken(call.tool, call.caller); err != nil {
		writeMintFailure(w, err)
		return
	}
	switch call.tool.Backing.Kind {
	case proxy.ToolBackingFunction:
		a.callFunction(w, call)
	case proxy.ToolBackingSQL:
		a.callSQL(w, call)
	default:
		utilities.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "tool_misconfigured"})
	}
}

// toolLane is where a tool waits: a SQL tool for the transaction pool, anything else with the functions.
func (a *appMCP) toolLane(tool proxy.AppMCPTool) *lane {
	if tool.Backing.Kind == proxy.ToolBackingSQL {
		return a.line.transactions
	}
	return a.line.functions
}

// mintToolToken is the 60 second token a tool's backing is called with. A function's token also carries the
// tool it was minted for and the scopes the caller's grant holds (studioauth.MintAppMCPToolToken), which the
// generated wrapper reads to refuse a call that did not come through this route (review H1, L4). A SQL tool's
// token becomes the database session's request.jwt.claims, which are the user's own and name no tool.
func (a *appMCP) mintToolToken(tool proxy.AppMCPTool, c appCaller) (string, error) {
	if tool.Backing.Kind == proxy.ToolBackingFunction {
		return studioauth.MintAppMCPToolToken(a.secret, a.wantAud, c.claims, tool.Name, c.scopes, a.now())
	}
	return studioauth.MintAppMCPUserToken(a.secret, a.wantAud, c.claims, a.now())
}

// admitTool is steps 1 to 3 of spec 7.1: the tool is declared and on, the token may write if the tool can,
// and the tool's access rule lets this caller in. It answers the refusal itself when one applies.
func (a *appMCP) admitTool(w http.ResponseWriter, c appCaller, r *http.Request) (proxy.AppMCPTool, bool) {
	app, _ := a.app(r)
	name := chi.URLParam(r, "name")
	tool, ok := app.Tool(name)
	var scopeRef *appRefusal
	if !tool.ReadOnly {
		scopeRef = requireWrite(c.scopes)
	}
	switch {
	case !ok || !app.ToolAllowed(name):
		utilities.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "not_exposed"})
	case scopeRef != nil:
		writeAppRefusal(w, scopeRef)
	case !toolAllowed(tool.Access, c):
		utilities.WriteJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
	default:
		return tool, true
	}
	return proxy.AppMCPTool{}, false
}

// toolCall is one custom tool call that has passed every check, ready to run.
type toolCall struct {
	tool   proxy.AppMCPTool
	caller appCaller
	// token is the minted 60 second user token.
	token string
	// args are the top-level arguments, and body the arguments as sent.
	args map[string]json.RawMessage
	body []byte
	req  *http.Request
}

// maxOutput is the byte cap of this call: the manifest's, kept in 1..txwrite.MaxOutputBytes. The CLI holds
// the same ceiling, but a manifest edited by hand must not make the gateway buffer a function's answer
// without limit (review L5).
func (t toolCall) maxOutput() int { return txwrite.ClampOutput(t.tool.MaxOutputBytes) }

// readToolInput reads the body, capped, and judges it against the tool's input schema (step 4).
func (a *appMCP) readToolInput(w http.ResponseWriter, r *http.Request, tool proxy.AppMCPTool) (map[string]json.RawMessage, []byte, bool) {
	schema, err := parseToolSchema(tool.Input)
	if err != nil {
		utilities.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "tool_misconfigured"})
		return nil, nil, false
	}
	body, err := bodyBytes(r, maxToolBody)
	if err != nil {
		writeInvalidInput(w, &inputError{message: "the arguments could not be read"})
		return nil, nil, false
	}
	args, bad := checkToolInput(body, schema)
	if bad != nil {
		writeInvalidInput(w, bad)
		return nil, nil, false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}")
	}
	return args, body, true
}

func writeInvalidInput(w http.ResponseWriter, e *inputError) {
	utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_input", "path": e.path, "message": e.message})
}

// callFunction forwards to the project's function (step 6, function). The function gets the caller's
// minted token and the markers, and finds out who is asking by asking the auth server with that token.
func (a *appMCP) callFunction(w http.ResponseWriter, call toolCall) {
	r := call.req
	if refusesHandlerCall(r, a.cfg.ServiceRoleKey, a.handlers, call.tool.Backing.Function) {
		writeHandlerRefusal(w)
		return
	}
	target, ok := a.functionTarget(w, r, call.tool.Backing.Function)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), toolFunctionTimeout)
	defer cancel()
	resp, err := a.sendToFunction(ctx, target, call)
	if err != nil {
		writeUpstreamFailure(w, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	writeFunctionAnswer(w, resp, call)
}

// redacted replaces the minted token in a function's answer.
const redacted = "[redacted]"

// writeFunctionAnswer passes on what the function answered, marked as its own, up to the tool's
// cap. The minted token is taken out of it: a function that echoes its Authorization header must
// not hand the agent a token that works on the app's API outside the app MCP.
func writeFunctionAnswer(w http.ResponseWriter, resp *http.Response, call toolCall) {
	// One token more than the cap is read, so a token that starts inside the cap is read whole.
	limit := call.maxOutput() + 1 + len(call.token)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)))
	if err != nil {
		writeUpstreamFailure(w, err)
		return
	}
	answer := redactAnswer(raw, call.token, len(raw) == limit)
	if len(raw) > call.maxOutput() {
		answer = answer[:min(len(answer), call.maxOutput()+1)]
		// Redacting can bring a cut answer back under the cap, so the MCP is told it was cut.
		w.Header().Set(outputCutHeader, "true")
	}
	w.Header().Set("Content-Type", strings.ReplaceAll(contentTypeOf(resp.Header), call.token, redacted))
	w.Header().Set(proxy.AppMCPFunctionAnswerHeader, "true")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(answer)
}

// tokenStart is how much of a token is looked for first. A short text is found many times faster than a
// whole token, and an answer without it, which is nearly every one, is passed on as it is.
const tokenStart = 32

// redactAnswer takes the token out of an answer. When the read stopped short of the answer's end it
// may hold the start of a token, which is taken off too.
func redactAnswer(raw []byte, token string, short bool) []byte {
	out := raw
	if bytes.Contains(raw, []byte(token[:min(len(token), tokenStart)])) {
		out = bytes.ReplaceAll(raw, []byte(token), []byte(redacted))
	}
	if !short {
		return out
	}
	for n := min(len(token)-1, len(out)); n > 0; n-- {
		if bytes.HasSuffix(out, []byte(token[:n])) {
			return out[:len(out)-n]
		}
	}
	return out
}

// sendToFunction posts the arguments to the function. A request that cannot be built is answered as an
// upstream that cannot be reached: the target was made from a parsed worker URL and an escaped name.
func (a *appMCP) sendToFunction(ctx context.Context, target string, call toolCall) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(call.body))
	if err != nil {
		return nil, err
	}
	a.setFunctionHeaders(req.Header, call)
	return a.toolHTTP.Do(req)
}

// functionTarget is the URL of the function on the worker that serves it, as the invocation proxy resolves
// it. It answers the failure itself when there is none.
func (a *appMCP) functionTarget(w http.ResponseWriter, r *http.Request, function string) (string, bool) {
	m := a.manifestFor(r)
	if !serviceswitch.On(m, a.cfg, proxy.ServiceFunctions) {
		utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "functions_unavailable"})
		return "", false
	}
	base, err := resolveFunctionsUpstreamURL(a.cfg, m, function, a.inProcessDeno)
	if errors.Is(err, errUnknownFunction) {
		utilities.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "function_not_found"})
		return "", false
	}
	if err != nil {
		utilities.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream_unavailable"})
		return "", false
	}
	return functionInvokeURL(base, function), true
}

// setFunctionHeaders is the whole header set a function sees. The caller's own request headers are not
// forwarded, so nothing the MCP's client sent reaches the function but through the arguments.
func (a *appMCP) setFunctionHeaders(h http.Header, call toolCall) {
	h.Set("Content-Type", "application/json")
	h.Set("Authorization", "Bearer "+call.token)
	if a.anonKey != "" {
		h.Set("apikey", a.anonKey)
	}
	h.Set(viaHeader, viaMCP)
	h.Set(mcpClientHeader, call.caller.clientID)
	h.Set(mcpToolHeader, call.tool.Name)
}

func contentTypeOf(h http.Header) string {
	if ct := h.Get("Content-Type"); ct != "" {
		return ct
	}
	return "application/json"
}

func writeUpstreamFailure(w http.ResponseWriter, err error) {
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		utilities.WriteJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "timeout"})
		return
	}
	utilities.WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream_unavailable"})
}

// callSQL runs a SQL tool read only on the transaction path (step 6, sql). The function and its argument
// casts come from the manifest; the request supplies values and nothing else.
func (a *appMCP) callSQL(w http.ResponseWriter, call toolCall) {
	fn, ok := sqlFunction(call.tool.Backing.Function)
	if !ok {
		utilities.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "tool_misconfigured"})
		return
	}
	res, err := a.writes().Read(call.req.Context(), a.readCall(call, fn, mintedClaims(call.token)))
	if err != nil {
		writeToolTxError(w, txwrite.MapError(err, "", ""))
		return
	}
	rows, dropped := fitRows(res.Rows, call.maxOutput())
	if res.Cut || dropped {
		w.Header().Set(outputCutHeader, "true")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(joinRows(rows))
}

// readCall is what the transaction path is asked to run: the manifest's function and argument types, and the
// request's values for them. An argument the call did not give is NULL.
func (a *appMCP) readCall(call toolCall, fn pgx.Identifier, claims jwt.MapClaims) txwrite.ReadCall {
	args := make([]txwrite.Arg, len(call.tool.Backing.Args))
	for i, arg := range call.tool.Backing.Args {
		args[i] = txwrite.Arg{Value: call.args[arg.Name], Type: arg.Type}
	}
	return txwrite.ReadCall{
		Identity: txwrite.Identity{
			Claims: claims, ClientID: call.caller.clientID, RequestID: middleware.GetReqID(call.req.Context()),
			Schema: a.restSchema(call.req),
		},
		Function: fn, Args: args, MaxBytes: call.maxOutput(),
	}
}

// sqlFunction reads the manifest's schema-qualified function name. A SQL tool's function is in the
// supatype_mcp schema and nowhere else, so a manifest that names another schema is not run.
func sqlFunction(qualified string) (pgx.Identifier, bool) {
	schema, name, found := strings.Cut(qualified, ".")
	if !found || schema != sqlToolSchema || name == "" || strings.Contains(name, ".") {
		return nil, false
	}
	return pgx.Identifier{schema, name}, true
}

// mintedClaims reads back the claims of the token this gateway has just signed, which need no checking.
func mintedClaims(token string) jwt.MapClaims {
	claims := jwt.MapClaims{}
	_, _, _ = jwt.NewParser().ParseUnverified(token, claims) // our own token, signed a moment ago
	return claims
}

// fitRows drops rows from the end until the JSON array they make fits max bytes. The transaction path caps
// the rows alone, so the brackets and commas of the array are made room for here.
func fitRows(rows []json.RawMessage, max int) ([]json.RawMessage, bool) {
	size := 2
	for i, row := range rows {
		size += len(row)
		if i > 0 {
			size++
		}
	}
	dropped := false
	for len(rows) > 0 && size > max {
		size -= len(rows[len(rows)-1])
		if len(rows) > 1 {
			size--
		}
		rows, dropped = rows[:len(rows)-1], true
	}
	return rows, dropped
}

func joinRows(rows []json.RawMessage) []byte {
	out := []byte("[")
	for i, row := range rows {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, row...)
	}
	return append(out, ']')
}

// writeToolTxError answers a failure of the transaction path as design 3.7 says. The message of a
// database error is its primary text only, never a detail, a hint or the SQL, and only the codes that carry
// a message of the tool's or the caller's own (tool_failed, invalid_input) put one in the answer. A RAISE
// message written by the project's developer is passed through on purpose (txwrite.mapError).
func writeToolTxError(w http.ResponseWriter, e *txwrite.Error) {
	body := map[string]string{"error": e.Code}
	switch e.Code {
	case txwrite.CodeToolFailed, txwrite.CodeInvalidInput:
		body["message"] = e.Message
	}
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfter))
	}
	utilities.WriteJSON(w, e.Status, body)
}

// idleToolConns is how many connections to the functions worker are kept for the next call. Go keeps two,
// so a project with more tools running at once would open a connection for nearly every call.
const idleToolConns = 32

// newToolHTTPClient is the client function tools are called with: a redirect is an answer, not a
// reason to send the caller's minted token somewhere else.
func newToolHTTPClient() *http.Client {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: idleToolConns}
	return &http.Client{
		Transport:     transport,
		Timeout:       toolFunctionTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
