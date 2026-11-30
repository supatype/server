package modelhooks

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/utilities"
)

// MaxBodyBytes caps what will be buffered to show a hook.
//
// A before hook cannot be called without the body, so an oversized body is refused rather than
// waved through: skipping the hook would mean a write the schema said to validate arriving
// unvalidated, with nothing in the response to say so.
const MaxBodyBytes int64 = 1 << 20 // 1 MiB

// afterHookTimeout bounds the whole after-phase, separately from the per-hook timeout, so a slow
// after hook cannot hold a connection open indefinitely once the client already has its answer.
const afterHookTimeout = 30 * time.Second

// UpstreamResolver returns the URL to POST a named function to.
// Wired to the server's existing functions resolution rather than duplicating it.
type UpstreamResolver func(req *http.Request, function string) (string, error)

// Claims is the caller identity a hook payload carries.
type Claims struct {
	Sub   string `json:"sub"`
	Role  string `json:"role"`
	Email string `json:"email,omitempty"`
}

// ClaimsFunc reads the verified caller identity from a request, or nil for an anonymous one.
type ClaimsFunc func(*http.Request) *Claims

// HooksFunc returns the current hook map. It is read per request, since the manifest is hot-reloaded.
type HooksFunc func(*http.Request) map[string]TableHooksView

// TableHooksView is one table's hooks, decoupled from the manifest type so this package does not
// depend on how they were delivered.
type TableHooksView map[string]HookConfigEntry

// HookConfigEntry is one hook's configuration.
type HookConfigEntry struct {
	Function      string
	TimeoutMs     int
	OnUnavailable string
}

// Options configures Middleware.
type Options struct {
	Dispatcher *Dispatcher
	Hooks      HooksFunc
	// Validators supplies per-field rules. Optional: a project with none is the common case and
	// must stay free, which is why this is a separate lookup rather than a field on every hook view.
	Validators   ValidatorsFunc
	ResolveURL   UpstreamResolver
	Claims       ClaimsFunc
	RequestID    func(*http.Request) string
	MaxBodyBytes int64
	// Callback mints the `previous()` path. Optional: without it the context simply has no
	// `previous`, which the generated types already model as absent rather than as a broken call.
	Callback *Callback
	// AfterRows decides whether an after hook fires here or from the change log, and where its rows
	// come from when it fires here. Optional: without it the after path behaves as released.
	AfterRows *AfterRows
	// Drafts reads the snapshot a publish would put live, so its hooks and validators can judge it.
	// Without one, a publish of a hooked table is refused rather than let through unchecked.
	Drafts DraftLoader
}

type payload struct {
	Table     string          `json:"table"`
	Operation Operation       `json:"operation"`
	RequestID string          `json:"requestId"`
	User      *Claims         `json:"user"`
	Rows      json.RawMessage `json:"rows,omitempty"`
	Patch     json.RawMessage `json:"patch,omitempty"`
	Filter    string          `json:"filter,omitempty"`
	// PreviousPath is a path, not a URL: the worker already knows how to reach the stack and the
	// server does not know its own in-network address. The generated adapter joins them.
	PreviousPath string `json:"previousPath,omitempty"`
}

// marshalPayload is a seam. A payload is built from a table name, an operation,
// a request id and bytes already read off the wire, so it cannot fail to encode
// and the two error branches below are unreachable in production. They are kept
// because a before hook that silently did not run would let a write the schema
// said to validate arrive unvalidated.
var marshalPayload = json.Marshal

// Middleware runs a table's declared hooks around a write.
//
// Mounted inside the response cache, so a cached read never reaches it. A request with no hook work
// is handed straight through with its body untouched. That is the overwhelmingly common case, and it
// must stay free.
func Middleware(opts Options) func(http.Handler) http.Handler {
	maxBody := opts.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = MaxBodyBytes
	}

	return func(next http.Handler) http.Handler {
		return &hookHandler{opts: opts, maxBody: maxBody, next: next}
	}
}

// hookHandler is Middleware's handler around one next handler.
type hookHandler struct {
	opts    Options
	maxBody int64
	next    http.Handler
}

func (h *hookHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// Only this middleware may say the request path fired an after hook.
	req.Header.Del(RequestPathHeader)
	req = withSurface(req)
	if kind, ok := lifecycleCall(req); ok {
		h.serveLifecycle(w, req, kind)
		return
	}
	target := classifyFor(req, h.opts.Hooks, h.opts.Validators)
	if !target.HasWork() {
		h.next.ServeHTTP(w, req)
		return
	}

	depth := hookDepth(req)
	if refuseTooDeep(w, target, depth) {
		return
	}

	log := hookLog(target)
	body, ok := readBody(w, req, h.maxBody, log)
	if !ok {
		return
	}
	if body, ok = h.beforeWrite(w, req, target, body, log, depth); !ok {
		return
	}
	h.forward(w, req, target, body, log, depth)
}

// hookLog is the logger for one hooked write.
func hookLog(target Target) *logrus.Entry {
	return logrus.WithFields(logrus.Fields{
		"component": "model_hook",
		"table":     target.Table,
		"operation": string(target.Operation),
	})
}

// refuseTooDeep answers a write whose hook chain is too deep, reporting whether it did.
func refuseTooDeep(w http.ResponseWriter, target Target, depth int) bool {
	if depth < MaxHookDepth {
		return false
	}
	hookLog(target).WithField("depth", depth).Error("hook chain too deep; refusing the write")
	// Refused, not run without its hooks: a validation hook that stopped running must not let writes
	// through. 508 is the honest status: the request is well formed and the server detected a loop
	// while answering it.
	utilities.WriteJSON(w, http.StatusLoopDetected, map[string]string{
		"message": "This write is too many hooks deep, so it was not applied",
	})
	return true
}

// beforeWrite runs the validators and the before hook, and restores the body for the proxy,
// replaced or not. It reports false when either answered the client instead.
func (h *hookHandler) beforeWrite(w http.ResponseWriter, req *http.Request, target Target, body []byte, log *logrus.Entry, depth int) ([]byte, bool) {
	// Field validators run before the hook. A hook may rewrite the body, and a validator that ran
	// afterwards would be judging values the author never sent, while one that runs first judges
	// exactly what arrived.
	if len(target.Validators) > 0 && !runValidators(w, req, target, body, h.opts, log, depth) {
		return nil, false
	}
	if target.Before != nil {
		outcome, proceed := runBefore(w, req, target, body, h.opts, log, depth)
		if !proceed {
			return nil, false
		}
		if outcome.Kind == OutcomeReplace {
			body = outcome.Body
		}
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return body, true
}

// forward proxies the write, and fires the after hook here when the change-log listener does not.
func (h *hookHandler) forward(w http.ResponseWriter, req *http.Request, target Target, body []byte, log *logrus.Entry, depth int) {
	h.forwardAs(w, req, req, target, body, log, depth)
}

// forwardAs is forward with a separate request to describe the write to an after hook. A publish
// forwards the caller's own RPC call but tells the hook about the update it performs, whose filter
// the call does not carry.
func (h *hookHandler) forwardAs(w http.ResponseWriter, req, described *http.Request, target Target, body []byte, log *logrus.Entry, depth int) {
	shape, shaped, fireHere := h.opts.AfterRows.route(req, target.Table)
	// A shaped table is one the listener handles too, so a write whose hook fires here is marked for
	// the listener to skip.
	h.opts.AfterRows.mark(req, target.Table, target.After != nil && fireHere && shaped)
	if target.After == nil || !fireHere {
		// No after hook, or the change-log listener delivers it for every writer.
		h.next.ServeHTTP(w, req)
		return
	}

	rec := &recorder{ResponseWriter: w, captureBody: wantsRepresentation(req)}
	h.next.ServeHTTP(rec, req)
	runAfter(described, target, rec, h.opts, log, depth, afterInput{body: body, shape: shape, shaped: shaped})
}

// classifyFor adapts the caller-supplied hook map into what Classify needs.
func classifyFor(req *http.Request, hooks HooksFunc, validators ValidatorsFunc) Target {
	declared, fields := declaredFor(req, hooks, validators)
	if declared == nil && fields == nil {
		return Target{}
	}
	return classifyWith(req, declared, fields)
}

// declaredFor reads the hook and validator maps for a request.
func declaredFor(req *http.Request, hooks HooksFunc, validators ValidatorsFunc) (map[string]TableHooksView, map[string]TableValidatorsView) {
	var declared map[string]TableHooksView
	if hooks != nil {
		declared = hooks(req)
	}
	var fields map[string]TableValidatorsView
	if validators != nil {
		fields = validators(req)
	}
	return declared, fields
}

// readBody buffers the request body under the cap.
//
// Refusing an oversized body is deliberate: the alternative is calling the hook without it (a lie) or
// skipping the hook (a silent hole).
func readBody(w http.ResponseWriter, req *http.Request, max int64, log *logrus.Entry) ([]byte, bool) {
	if req.Body == nil {
		return nil, true
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, max+1))
	if err != nil {
		log.WithError(err).Warn("could not read request body for a hooked write")
		utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"message": "Could not read request body"})
		return nil, false
	}
	if int64(len(body)) > max {
		log.WithField("limit", max).Warn("request body too large to show a hook")
		utilities.WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"message": "Request body is larger than this table's hook can be shown",
		})
		return nil, false
	}
	return body, true
}

// runBefore calls the before hook and applies its answer. The bool reports whether to continue.
func runBefore(w http.ResponseWriter, req *http.Request, target Target, body []byte, opts Options, log *logrus.Entry, depth int) (Outcome, bool) {
	cfg := *target.Before
	view := HookConfigView{TimeoutMs: cfg.TimeoutMs, OnUnavailable: cfg.OnUnavailable}
	log = log.WithFields(logrus.Fields{"event": target.BeforeEvent, "function": cfg.Function})

	url, err := opts.ResolveURL(req, cfg.Function)
	if err != nil {
		return unavailable(w, view, target.BeforeEvent, "resolving the function URL: "+err.Error(), log)
	}

	encoded, err := marshalPayload(buildPayload(req, target, body, opts))
	if err != nil {
		return unavailable(w, view, target.BeforeEvent, "encoding the hook payload: "+err.Error(), log)
	}

	outcome := opts.Dispatcher.Call(req.Context(), url, target.BeforeEvent, view, encoded, depth+1)
	switch outcome.Kind {
	case OutcomeReject:
		writeRejection(w, log, outcome)
		return outcome, false

	case OutcomeUnavailable:
		return unavailable(w, view, target.BeforeEvent, outcome.Reason, log)

	default:
		return outcome, true
	}
}

// writeRejection answers with the hook's own status and message. Nothing is added: a hook that chose
// 409 means 409.
func writeRejection(w http.ResponseWriter, log *logrus.Entry, outcome Outcome) {
	log.WithField("status", outcome.Status).Info("hook rejected the write")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(outcome.Status)
	if len(outcome.Body) > 0 {
		_, _ = w.Write(outcome.Body)
	}
}

// unavailable applies the per-hook policy for a hook that did not answer.
func unavailable(
	w http.ResponseWriter,
	view HookConfigView,
	event string,
	reason string,
	log *logrus.Entry,
) (Outcome, bool) {
	if view.RejectsWhenUnavailable(event) {
		log.WithField("reason", reason).Error("hook unavailable; refusing the write")
		// 503, not the hook's silence dressed as a validation failure: the caller's request was fine
		// and retrying it later may work, which is exactly what this status says.
		utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{
			"message": "A hook for this table could not be reached, so the write was not applied",
		})
		return Outcome{Kind: OutcomeUnavailable, Reason: reason}, false
	}
	log.WithField("reason", reason).Warn("hook unavailable; allowing the write")
	return Outcome{Kind: OutcomeProceed}, true
}

// afterInput is what the after phase needs from the before phase: the body as sent to PostgREST,
// and the table's shape when the manifest has one.
type afterInput struct {
	body   []byte
	shape  TableShape
	shaped bool
}

// runAfter fires the after hook once the client already has its answer.
func runAfter(req *http.Request, target Target, rec *recorder, opts Options, log *logrus.Entry, depth int, in afterInput) {
	if rec.status < 200 || rec.status >= 300 {
		// The write did not happen, so there is nothing to react to.
		return
	}
	cfg := *target.After
	log = log.WithFields(logrus.Fields{"event": target.AfterEvent, "function": cfg.Function})

	url, err := opts.ResolveURL(req, cfg.Function)
	if err != nil {
		log.WithError(err).Warn("after hook not called: could not resolve the function URL")
		return
	}

	// Detached from the request context on purpose. The client has its response, and cancelling the
	// hook because the connection closed would drop side effects the write already earned.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), afterHookTimeout)
	defer cancel()

	encoded, err := marshalPayload(afterPayload(ctx, req, target, rec, opts, in))
	if err != nil {
		log.WithError(err).Warn("after hook not called: could not encode the payload")
		return
	}
	view := HookConfigView{TimeoutMs: cfg.TimeoutMs, OnUnavailable: cfg.OnUnavailable}
	logAfterOutcome(log, opts.Dispatcher.Call(ctx, url, target.AfterEvent, view, encoded, depth+1))
}

// logAfterOutcome logs what an after hook answered, when that is worth a line.
func logAfterOutcome(log *logrus.Entry, outcome Outcome) {
	switch outcome.Kind {
	case OutcomeReject:
		// An after hook cannot undo a committed write, so a rejection is only a log line. It is worth
		// one, because a hook returning 4xx here probably expected to be able to stop something.
		log.WithField("status", outcome.Status).Warn("after hook rejected, but the write already happened")
	case OutcomeUnavailable:
		log.WithField("reason", outcome.Reason).Warn("after hook unavailable")
	}
}

// afterPayload is the request-path after hook's context.
//
// A table with a shape gets its written rows read back by key as the service role where the write
// pins them, and its restricted columns stripped either way. A table without one keeps the released
// behaviour: rows only when the caller asked for return=representation.
func afterPayload(ctx context.Context, req *http.Request, target Target, rec *recorder, opts Options, in afterInput) afterBody {
	body := afterBody{
		Table:     target.Table,
		Operation: target.Operation,
		RequestID: requestID(req, opts),
		User:      claimsFor(req, opts),
	}
	if in.shaped {
		body.Rows = opts.AfterRows.rows(ctx, req, target, in.body, rec, in.shape)
	} else if rec.captureBody && rec.body.Len() > 0 {
		body.Rows = json.RawMessage(rec.body.Bytes())
	}
	if target.Operation == OpDelete || target.Operation == OpUpdate {
		filter := req.URL.RawQuery
		body.Filter = &filter
	}
	return body
}

// afterBody is the request-path after hook's payload. Filter is a pointer because an update or
// delete always carries it, even when it is empty, and an insert never does.
type afterBody struct {
	Table     string          `json:"table"`
	Operation Operation       `json:"operation"`
	RequestID string          `json:"requestId"`
	User      *Claims         `json:"user"`
	Rows      json.RawMessage `json:"rows,omitempty"`
	Filter    *string         `json:"filter,omitempty"`
}

func buildPayload(req *http.Request, target Target, body []byte, opts Options) payload {
	p := payload{
		Table:     target.Table,
		Operation: target.Operation,
		RequestID: requestID(req, opts),
		User:      claimsFor(req, opts),
	}
	filter := req.URL.RawQuery
	if target.publish {
		filter = target.filter
	}
	switch target.Operation {
	case OpInsert:
		p.Rows = rowsPayload(body)
	case OpUpdate:
		p.Patch = json.RawMessage(body)
		p.Filter = filter
	case OpDelete:
		p.Filter = filter
	}
	// A publish whose record cannot be named by key has no filter, and previous() with no filter
	// would hand the hook the table rather than the record, so it gets none.
	if opts.Callback != nil && !(target.publish && filter == "") {
		p.PreviousPath = opts.Callback.Path(req, target.Operation, target.Table, filter)
	}
	return p
}

// rowsPayload always presents an insert as an array, so a handler never has to branch on whether it
// received one row or several.
func rowsPayload(body []byte) json.RawMessage {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return json.RawMessage("[]")
	}
	if trimmed[0] == '[' {
		return json.RawMessage(trimmed)
	}
	return json.RawMessage(append(append([]byte("["), trimmed...), ']'))
}

func requestID(req *http.Request, opts Options) string {
	if opts.RequestID != nil {
		return opts.RequestID(req)
	}
	return req.Header.Get("X-Request-Id")
}

func claimsFor(req *http.Request, opts Options) *Claims {
	if opts.Claims == nil {
		return nil
	}
	return opts.Claims(req)
}

// wantsRepresentation reports whether the caller asked PostgREST to return the written rows, which is
// the only case where an after hook can be shown them.
func wantsRepresentation(req *http.Request) bool {
	for _, prefer := range req.Header.Values("Prefer") {
		if strings.Contains(prefer, "return=representation") {
			return true
		}
	}
	return false
}

// recorder passes the proxy's response through while noting its status, and its body only when an
// after hook can actually be shown it.
type recorder struct {
	http.ResponseWriter
	status      int
	captureBody bool
	body        bytes.Buffer
}

// Unwrap lets http.ResponseController reach the writer underneath.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *recorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.captureBody {
		// Bounded by the same cap as a request body: a hook shown a 40MB result set is a memory
		// problem, not a feature.
		if int64(r.body.Len()) < MaxBodyBytes {
			r.body.Write(p)
		}
	}
	return r.ResponseWriter.Write(p)
}
