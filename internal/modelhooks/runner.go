package modelhooks

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/sirupsen/logrus"
)

// Refusal is an answer a check decided on and did not write. The REST middleware writes it to the
// response unchanged, and the transaction path (`internal/txwrite`) maps it to its own error, so the
// two cannot disagree about what a validator or a hook said.
type Refusal struct {
	Status int
	// Body is exactly what the middleware writes: a hook's own body verbatim, or the JSON the
	// server built.
	Body json.RawMessage
	// Field names the field a validator refused, and is empty for everything else.
	Field string
}

// write answers the client with the refusal.
func (r *Refusal) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.Status)
	if len(r.Body) > 0 {
		_, _ = w.Write(r.Body)
	}
}

// jsonRefusal is a refusal whose body is v encoded as the response helpers encode it (with the
// trailing newline), so a refusal written later is byte for byte the answer written before.
func jsonRefusal(status int, v any) *Refusal {
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(v)
	return &Refusal{Status: status, Body: buf.Bytes()}
}

// tooDeepRefusal is the answer to a write whose hook chain is too deep.
func tooDeepRefusal(target Target, depth int) *Refusal {
	hookLog(target).WithField("depth", depth).Error("hook chain too deep; refusing the write")
	// Refused, not run without its hooks: a validation hook that stopped running must not let writes
	// through. 508 is the honest status: the request is well formed and the server detected a loop
	// while answering it.
	return jsonRefusal(http.StatusLoopDetected, map[string]string{
		"message": "This write is too many hooks deep, so it was not applied",
	})
}

// Runner runs a table's validators and hooks for a caller that is not the REST middleware. It is the
// middleware's own code behind a narrower door: the same options, the same functions, the same
// answers, with the refusal handed back instead of written. Safe for concurrent use.
type Runner struct{ opts Options }

// NewRunner builds a Runner from the options the middleware is built from, so the dispatcher,
// resolver, claims, callback and after rows are shared.
func NewRunner(opts Options) *Runner { return &Runner{opts: opts} }

// TargetFor is the hook work a write of kind op to table implies, read from the hook and validator
// maps for req.
func (r *Runner) TargetFor(req *http.Request, table string, op Operation) Target {
	declared, fields := declaredFor(req, r.opts.Hooks, r.opts.Validators)
	return targetFor(table, op, declared, fields)
}

// Before runs the field validators and then the before hook, as the middleware does. filter is the
// PostgREST filter the write is aimed at, passed in rather than read from the request. It returns
// the body to write, which is the hook's replacement when it gave one, or the refusal to answer with.
//
// A depth at MaxHookDepth is refused before anything is called.
func (r *Runner) Before(req *http.Request, t Target, body []byte, filter string, depth int) ([]byte, *Refusal) {
	req = withSurface(req) // the hook is told an agent made the write, as it is on the request path
	if depth >= MaxHookDepth {
		return nil, tooDeepRefusal(t, depth)
	}
	return beforeChecks(req, t, body, filter, r.opts, hookLog(t), depth)
}

// beforeChecks is the validators and then the before hook, shared by the middleware and the Runner.
//
// Field validators run first. A hook may rewrite the body, and a validator that ran afterwards would
// be judging values the author never sent, while one that runs first judges exactly what arrived.
func beforeChecks(req *http.Request, target Target, body []byte, filter string, opts Options, log *logrus.Entry, depth int) ([]byte, *Refusal) {
	if refusal := opts.refused(req, target); refusal != nil {
		return nil, refusal
	}
	if len(target.Validators) > 0 {
		if refusal := validateFields(req, target, body, opts, log, depth); refusal != nil {
			return nil, refusal
		}
	}
	if target.Before == nil {
		return body, nil
	}
	outcome, refusal := callBefore(req, target, body, filter, opts, log, depth)
	if refusal != nil {
		return nil, refusal
	}
	if outcome.Kind == OutcomeReplace {
		return outcome.Body, nil
	}
	return body, nil
}

// After fires the after hook for a write that has been committed, with the written rows read back
// as the service role and stripped as the request path does. keys names the rows; when nil they are
// derived from body and filter where the write pins them. The call is detached from req's
// cancellation and bounded by afterHookTimeout, and it returns when the hook has answered.
//
// The caller decides whether this path fires at all (AfterRows.FiresHere); After does not.
func (r *Runner) After(req *http.Request, t Target, body []byte, filter string, keys []map[string]string, depth int) {
	if t.After == nil {
		return
	}
	req = withSurface(req)
	shape, shaped, _ := r.opts.AfterRows.FiresHere(req, t.Table)
	callAfter(req, t, r.opts, hookLog(t), depth, func(ctx context.Context) afterBody {
		out := afterBody{
			Table:     t.Table,
			Operation: t.Operation,
			RequestID: requestID(req, r.opts),
			User:      claimsFor(req, r.opts),
		}
		if shaped {
			if keys == nil {
				keys = writtenKeys(t.Operation, body, filter, shape.PrimaryKey)
			}
			if rows, ok := r.opts.AfterRows.readBack(ctx, req, t, shape, keys); ok {
				out.Rows = rows
			}
		}
		if t.Operation == OpDelete || t.Operation == OpUpdate {
			out.Filter = &filter
		}
		return out
	})
}
