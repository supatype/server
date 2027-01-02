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
	// RowsPerCall is the most rows one after-hook call carries, zero for the default.
	RowsPerCall int
	// SkipLargeSaves lets later saves go to an after hook while a large one is still being sent.
	SkipLargeSaves bool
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
	// BeforeCalled is told that a before hook is about to be called for req. Optional: whoever refuses the
	// write later on must be able to say that the hook ran.
	BeforeCalled func(req *http.Request)
	// Admit judges a request before its body is read into memory for a hook or a validator. Optional: it
	// answers a refusal itself, and is false then.
	Admit func(w http.ResponseWriter, req *http.Request) bool
	// Refuse answers a write the caller can never make, before a hook or a validator is called for it: a
	// hook may act on another service, and must not for somebody the database is about to refuse. Nil
	// means the database decides. Optional: without it every hooked write reaches its hook.
	Refuse func(req *http.Request, table string, op Operation) *Refusal
}

// refused is Refuse's answer, or nil without one.
func (o Options) refused(req *http.Request, target Target) *Refusal {
	if o.Refuse == nil || (target.Before == nil && len(target.Validators) == 0) {
		return nil
	}
	refusal := o.Refuse(req, target.Table, target.Operation)
	if refusal != nil {
		hookLog(target).WithField("status", refusal.Status).Info("the caller may not make this write; no hook was called")
	}
	return refusal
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
	log := hookLog(target)
	if err := checkCallEnvelope(req); err != nil {
		log.WithError(err).Info("request envelope unreadable; refusing the write")
		utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"message": "Could not read the request: " + err.Error()})
		return
	}

	depth := hookDepth(req)
	if refuseTooDeep(w, target, depth) {
		return
	}

	body, ok := h.admittedBody(w, req, log)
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
	tooDeepRefusal(target, depth).write(w)
	return true
}

// beforeWrite runs the validators and the before hook, and restores the body for the proxy,
// replaced or not. It reports false when either answered the client instead.
func (h *hookHandler) beforeWrite(w http.ResponseWriter, req *http.Request, target Target, body []byte, log *logrus.Entry, depth int) ([]byte, bool) {
	body, refusal := beforeChecks(req, target, body, writeFilter(req, target), h.opts, log, depth)
	if refusal != nil {
		refusal.write(w)
		return nil, false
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
	shape, shaped, fireHere := h.opts.AfterRows.FiresHere(req, target.Table)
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

// admittedBody is readBody for a request that Admit lets through.
func (h *hookHandler) admittedBody(w http.ResponseWriter, req *http.Request, log *logrus.Entry) ([]byte, bool) {
	if h.opts.Admit != nil && !h.opts.Admit(w, req) {
		return nil, false
	}
	return readBody(w, req, h.maxBody, log)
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

// runBefore is callBefore for a request that answers over HTTP: it writes the refusal, if any. The
// bool reports whether to continue.
func runBefore(w http.ResponseWriter, req *http.Request, target Target, body []byte, opts Options, log *logrus.Entry, depth int) (Outcome, bool) {
	outcome, refusal := callBefore(req, target, body, writeFilter(req, target), opts, log, depth)
	if refusal != nil {
		refusal.write(w)
	}
	return outcome, refusal == nil
}

// callBefore calls the before hook and applies its answer. It returns the refusal the caller must
// answer with, or nil when the write may go on.
func callBefore(req *http.Request, target Target, body []byte, filter string, opts Options, log *logrus.Entry, depth int) (Outcome, *Refusal) {
	cfg := *target.Before
	view := HookConfigView{TimeoutMs: cfg.TimeoutMs, OnUnavailable: cfg.OnUnavailable}
	log = log.WithFields(logrus.Fields{"event": target.BeforeEvent, "function": cfg.Function})

	url, err := opts.ResolveURL(req, cfg.Function)
	if err != nil {
		return unavailableRefusal(view, target.BeforeEvent, "resolving the function URL: "+err.Error(), log)
	}

	encoded, err := marshalPayload(buildPayload(req, target, body, filter, opts))
	if err != nil {
		return unavailableRefusal(view, target.BeforeEvent, "encoding the hook payload: "+err.Error(), log)
	}

	if opts.BeforeCalled != nil {
		opts.BeforeCalled(req)
	}
	outcome := opts.Dispatcher.Call(req.Context(), url, target.BeforeEvent, view, encoded, depth+1)
	switch outcome.Kind {
	case OutcomeReject:
		return outcome, rejectionRefusal(log, outcome)

	case OutcomeUnavailable:
		return unavailableRefusal(view, target.BeforeEvent, outcome.Reason, log)

	default:
		return outcome, nil
	}
}

// rejectionRefusal is the hook's own status and message. Nothing is added: a hook that chose 409
// means 409.
func rejectionRefusal(log *logrus.Entry, outcome Outcome) *Refusal {
	log.WithField("status", outcome.Status).Info("hook rejected the write")
	return &Refusal{Status: outcome.Status, Body: outcome.Body}
}

// unavailableRefusal is the per-hook policy for a hook that did not answer, as a value.
func unavailableRefusal(
	view HookConfigView,
	event string,
	reason string,
	log *logrus.Entry,
) (Outcome, *Refusal) {
	if view.RejectsWhenUnavailable(event) {
		log.WithField("reason", reason).Error("hook unavailable; refusing the write")
		// 503, not the hook's silence dressed as a validation failure: the caller's request was fine
		// and retrying it later may work, which is exactly what this status says.
		return Outcome{Kind: OutcomeUnavailable, Reason: reason}, jsonRefusal(http.StatusServiceUnavailable, map[string]string{
			"message": "A hook for this table could not be reached, so the write was not applied",
		})
	}
	log.WithField("reason", reason).Warn("hook unavailable; allowing the write")
	return Outcome{Kind: OutcomeProceed}, nil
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
	callAfter(req, target, opts, log, depth, func(ctx context.Context) afterBody {
		return afterPayload(ctx, req, target, rec, opts, in)
	})
}

// callAfter calls the after hook with the payload build makes. Shared by the request path and by a
// write that did not come through the proxy.
func callAfter(req *http.Request, target Target, opts Options, log *logrus.Entry, depth int, build func(context.Context) afterBody) {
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

	encoded, err := marshalPayload(build(ctx))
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

// writeFilter is the PostgREST filter a hook is told the write was aimed at: the request's own, or
// the one a managed call names the record by.
func writeFilter(req *http.Request, target Target) string {
	if target.named {
		return target.filter
	}
	return req.URL.RawQuery
}

func buildPayload(req *http.Request, target Target, body []byte, filter string, opts Options) payload {
	p := payload{
		Table:     target.Table,
		Operation: target.Operation,
		RequestID: requestID(req, opts),
		User:      claimsFor(req, opts),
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
	// A managed call whose record cannot be named by key has no filter, and previous() with no filter
	// would hand the hook the table rather than the record, so it gets none.
	if opts.Callback != nil && !(target.named && filter == "") {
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
