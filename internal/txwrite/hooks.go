package txwrite

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/supatype/server/internal/modelhooks"
)

// stepWork is one step with what the hooks made of it. rows is a working copy: a hook's replacement
// lands here and the caller's plan is never changed.
type stepWork struct {
	step   Step
	target modelhooks.Target
	rows   []Row
	// hooked is set once the step's validators and before hook have run.
	hooked bool
}

func (w *stepWork) hasWork() bool { return w.target.HasWork() }

// opKinds is what each Op is to a hook and to the database: the operation a hook is told and the HTTP
// method a request for it carries. It is also the list of Ops a plan may use.
var opKinds = map[Op]struct {
	hook   modelhooks.Operation
	method string
}{
	OpInsert: {modelhooks.OpInsert, http.MethodPost},
	OpUpdate: {modelhooks.OpUpdate, http.MethodPatch},
	OpDelete: {modelhooks.OpDelete, http.MethodDelete},
}

// opKind is the entry for op. An Op the table does not know is read as an insert, and a plan that uses
// one is refused before anything runs.
func opKind(op Op) (modelhooks.Operation, string) {
	k, ok := opKinds[op]
	if !ok {
		k = opKinds[OpInsert]
	}
	return k.hook, k.method
}

func hookOp(op Op) modelhooks.Operation {
	hook, _ := opKind(op)
	return hook
}

func httpMethod(op Op) string {
	_, method := opKind(op)
	return method
}

// newWork copies the plan's steps and reads each table's hook work from the project's maps.
func (e *Executor) newWork(ctx context.Context, id Identity, plan Plan) []stepWork {
	out := make([]stepWork, len(plan.Steps))
	for i, s := range plan.Steps {
		out[i] = stepWork{step: s, rows: slices.Clone(s.Rows)}
		if e.runner != nil {
			req := bearerRequest(ctx, id, httpMethod(s.Op), s.Table.path())
			out[i].target = e.runner.TargetFor(req, s.Table.Name, hookOp(s.Op))
		}
	}
	return out
}

// refuseTooDeep ends a write whose hook chain is too deep before any statement or hook, as the
// middleware does. Nothing is refused when the tables have no hook work.
func (e *Executor) refuseTooDeep(ctx context.Context, id Identity, works []stepWork) error {
	if id.Depth < modelhooks.MaxHookDepth {
		return nil
	}
	for _, w := range works {
		if !w.hasWork() {
			continue
		}
		// Before answers a depth at the limit with the refusal, calling nothing.
		req := bearerRequest(ctx, id, httpMethod(w.step.Op), w.step.Table.path())
		if _, ref := e.runner.Before(req, w.target, nil, "", id.Depth); ref != nil {
			return refusalError(ref, Row{})
		}
	}
	return nil
}

// refused is refusalError, unless the budget ran out: a hook that did not answer because the call ran
// out of time is a timeout, not an unavailable hook.
func refused(ctx context.Context, ref *modelhooks.Refusal, row Row) error {
	if ctx.Err() != nil {
		return errTimeout()
	}
	return refusalError(ref, row)
}

// refusalError is what a validator or hook said, as the answer. Which row is to blame is row, which is
// the zero Row when the hook judged several at once.
func refusalError(ref *modelhooks.Refusal, row Row) *Error {
	switch {
	case ref.Field != "":
		var body struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(ref.Body, &body)
		msg := body.Message
		if msg == "" {
			msg = body.Error
		}
		return &Error{Status: ref.Status, Code: CodeValidation, Key: row.Key, Path: row.Path, Field: ref.Field, Message: msg, Body: ref.Body}
	case ref.Status == http.StatusServiceUnavailable:
		return &Error{Status: ref.Status, Code: CodeHookUnavailable, Key: row.Key, Path: row.Path}
	}
	return &Error{Status: ref.Status, Code: CodeRefused, Key: row.Key, Path: row.Path, Body: ref.Body}
}

// hookInvalid is a hook's answer the write path cannot use, blamed on the row it was about.
func hookInvalid(row Row, why string) *Error {
	return &Error{Status: http.StatusBadGateway, Code: CodeHookInvalid, Key: row.Key, Path: row.Path, Message: why}
}

// forEach runs fn for 0..n-1, up to HookConcurrency at once, and returns the error of the lowest index
// that failed. A budget spent before every item has run is a timeout, whatever the items said.
func (e *Executor) forEach(ctx context.Context, n int, fn func(ctx context.Context, i int) error) error {
	errs := make([]error, n)
	sem := make(chan struct{}, e.cfg.Budget.HookConcurrency)
	var failed atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < n && ctx.Err() == nil; i++ {
		sem <- struct{}{}
		if failed.Load() {
			<-sem
			break
		}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			if errs[i] = fn(ctx, i); errs[i] != nil {
				failed.Store(true)
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return errTimeout()
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// rowBody is what a hook is shown for one row: an insert is an array, an update is the patch.
func rowBody(op Op, fields map[string]json.RawMessage) []byte {
	obj, _ := json.Marshal(fields) // a map of raw JSON always encodes
	if op == OpInsert {
		return append(append([]byte("["), obj...), ']')
	}
	return obj
}

// filterOf is the PostgREST filter an update's hook is told the write is aimed at.
func filterOf(match map[string]string) string {
	q := url.Values{}
	for col, v := range match {
		q.Set(col, "eq."+v)
	}
	return q.Encode()
}

// validateRows runs the field validators of every row of the steps that are ready, so a validator
// failing on record 37 is known before any before hook has been called.
func (e *Executor) validateRows(ctx context.Context, id Identity, works []stepWork, ready func(int) bool) error {
	for i := range works {
		w := &works[i]
		if !ready(i) || len(w.target.Validators) == 0 {
			continue
		}
		only := w.target
		only.Before = nil
		err := e.forEach(ctx, len(w.rows), func(ctx context.Context, r int) error {
			row := w.rows[r]
			req := bearerRequest(ctx, id, httpMethod(w.step.Op), w.step.Table.path())
			_, ref := e.runner.Before(req, only, rowBody(w.step.Op, row.Fields), filterOf(row.Match), id.Depth)
			if ref != nil {
				return refused(ctx, ref, row)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// beforeHooks calls the before hook of every ready step and applies what each answered.
func (e *Executor) beforeHooks(ctx context.Context, id Identity, works []stepWork, ready func(int) bool) error {
	for i := range works {
		w := &works[i]
		if ready(i) && w.target.Before != nil {
			if err := e.beforeHook(ctx, id, w); err != nil {
				return err
			}
		}
		if ready(i) {
			w.hooked = true
		}
	}
	return nil
}

func (e *Executor) beforeHook(ctx context.Context, id Identity, w *stepWork) error {
	hook := w.target
	hook.Validators, hook.ValidatorFields = nil, nil
	switch w.step.Op {
	case OpInsert:
		return e.beforeInsert(ctx, id, w, hook)
	case OpDelete:
		return e.beforeDelete(ctx, id, w, hook)
	}
	return e.forEach(ctx, len(w.rows), func(ctx context.Context, r int) error {
		row := w.rows[r]
		if len(row.Fields) == 0 {
			return nil // nothing to change, so nothing for a hook to judge
		}
		req := bearerRequest(ctx, id, http.MethodPatch, w.step.Table.path())
		body := rowBody(OpUpdate, row.Fields)
		out, ref := e.runner.Before(req, hook, body, filterOf(row.Match), id.Depth)
		if ref != nil {
			return refused(ctx, ref, row)
		}
		if bytes.Equal(out, body) {
			return nil
		}
		fields, err := w.step.checkPatch(row, out)
		if err != nil {
			return err
		}
		w.rows[r].Fields = fields
		return nil
	})
}

// beforeDelete calls the before hook once for each row a delete names, with the filter that aims at it
// and no body, as the REST path calls it for a DELETE. A delete carries no field values, so a hook has
// nothing to replace and whatever it returns is not used.
func (e *Executor) beforeDelete(ctx context.Context, id Identity, w *stepWork, hook modelhooks.Target) error {
	return e.forEach(ctx, len(w.rows), func(ctx context.Context, r int) error {
		row := w.rows[r]
		req := bearerRequest(ctx, id, http.MethodDelete, w.step.Table.path())
		if _, ref := e.runner.Before(req, hook, nil, filterOf(row.Match), id.Depth); ref != nil {
			return refused(ctx, ref, row)
		}
		return nil
	})
}

// beforeInsert is one call with every new row, as the REST path makes it for a bulk insert.
func (e *Executor) beforeInsert(ctx context.Context, id Identity, w *stepWork, hook modelhooks.Target) error {
	body := rowsBody(w.rows)
	req := bearerRequest(ctx, id, http.MethodPost, w.step.Table.path())
	out, ref := e.runner.Before(req, hook, body, "", id.Depth)
	if ref != nil {
		return refused(ctx, ref, Row{})
	}
	if bytes.Equal(out, body) {
		return nil
	}
	var replaced []map[string]json.RawMessage
	if err := json.Unmarshal(out, &replaced); err != nil || len(replaced) != len(w.rows) {
		return hookInvalid(Row{}, "the hook did not return one row for each row it was given")
	}
	for i, fields := range replaced {
		if err := w.step.checkRow(w.rows[i], fields); err != nil {
			return err
		}
		w.rows[i].Fields = fields
	}
	return nil
}

// checkRow checks an insert row a hook returned: only real columns, and the upsert key still what the
// caller sent.
func (s Step) checkRow(row Row, fields map[string]json.RawMessage) error {
	if err := s.Table.checkColumns(row, fields); err != nil {
		return err
	}
	if err := checkFixed(row, fields); err != nil {
		return err
	}
	if k := s.Table.UpsertKey; k != "" && !sameKey(fields[k], row) {
		return hookInvalid(row, "the hook changed the key")
	}
	return nil
}

// checkPatch checks an update patch a hook returned, and drops the key from it when it only repeats it.
func (s Step) checkPatch(row Row, out []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(out, &fields); err != nil || fields == nil {
		return nil, hookInvalid(row, "the hook did not return a patch")
	}
	if err := s.Table.checkColumns(row, fields); err != nil {
		return nil, err
	}
	if err := checkFixed(row, fields); err != nil {
		return nil, err
	}
	if k := s.Table.UpsertKey; k != "" {
		if v, has := fields[k]; has {
			if !sameKey(v, row) {
				return nil, hookInvalid(row, "the hook changed the key")
			}
			delete(fields, k)
		}
	}
	return fields, nil
}

// checkFixed refuses a replacement that moved a column the request fixes: one filled from an earlier
// step's row (Row.From, whose value row.Fields holds by now) or one pinned to a literal (Row.Pinned). A
// child's foreign key is the parent the caller named, so a hook that changes it, or drops it from a row
// that carried it, would write the child under another parent. A column the row never carried may stay
// absent, and may be added only with the fixed value.
func checkFixed(row Row, fields map[string]json.RawMessage) error {
	for col, want := range fixedValues(row) {
		v, has := fields[col]
		if _, carried := row.Fields[col]; (!has && carried) || (has && !sameValue(want, v)) {
			return hookInvalid(row, "the hook changed a column that is fixed by the request")
		}
	}
	return nil
}

// fixedValues are the columns of row a hook may not move, each with the value it must keep as JSON.
func fixedValues(row Row) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(row.From)+len(row.Pinned))
	for col := range row.From {
		out[col] = row.Fields[col]
	}
	for col, text := range row.Pinned {
		out[col], _ = json.Marshal(text) // a string always encodes
	}
	return out
}

// sameValue reports whether two JSON values are the same scalar, as text, so a number written as a
// string by a hook is still the number.
func sameValue(a, b json.RawMessage) bool {
	at, aok := jsonText(a)
	bt, bok := jsonText(b)
	if aok && bok {
		return at == bt
	}
	return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
}

// checkColumns refuses a replacement that names a column the table does not have. Only names found in
// Table.Columns ever reach SQL, so this is also what keeps a hostile name out of it.
func (t Table) checkColumns(row Row, fields map[string]json.RawMessage) error {
	for name := range fields {
		if _, ok := t.Columns[name]; !ok {
			return hookInvalid(row, "the hook named a column the table does not have")
		}
	}
	return nil
}

// sameKey reports whether a hook's value for the upsert key is the one the caller sent: the canonical
// text, or the raw text it was canonicalised from.
func sameKey(v json.RawMessage, row Row) bool {
	text, ok := jsonText(v)
	return ok && (text == row.Key || text == row.rawKey)
}

// jsonText is a JSON scalar as text: a string unquoted, a number or boolean as written.
func jsonText(v json.RawMessage) (string, bool) {
	v = bytes.TrimSpace(v)
	if len(v) == 0 || bytes.Equal(v, []byte("null")) || v[0] == '{' || v[0] == '[' {
		return "", false
	}
	if v[0] == '"' {
		var s string
		if json.Unmarshal(v, &s) != nil {
			return "", false
		}
		return s, true
	}
	return string(v), true
}

// afterMark is the signed mark the change-log listener skips, for the first step whose after hook
// fires on this path for a table the listener also handles. One mark covers one table: a plan that
// writes two such tables has the listener deliver the later one itself (phase 4 decides what to do).
func (e *Executor) afterMark(ctx context.Context, id Identity, works []stepWork) string {
	if e.runner == nil || e.after == nil {
		return ""
	}
	for _, w := range works {
		if w.target.After == nil {
			continue
		}
		req := bearerRequest(ctx, id, httpMethod(w.step.Op), w.step.Table.path())
		if _, shaped, fires := e.after.FiresHere(req, w.step.Table.Name); fires && shaped {
			return e.after.Mark(w.step.Table.Name)
		}
	}
	return ""
}

// firesHere reports whether the request path fires this step's after hook, and so needs the primary
// key of what it wrote to read the rows back.
func (e *Executor) firesHere(ctx context.Context, id Identity, w stepWork) bool {
	if e.runner == nil || w.target.After == nil {
		return false
	}
	req := bearerRequest(ctx, id, httpMethod(w.step.Op), w.step.Table.path())
	_, _, fires := e.after.FiresHere(req, w.step.Table.Name)
	return fires
}

// writtenRow is what one row's statement gave back: the record and the extra columns read beside it.
type writtenRow struct {
	record json.RawMessage
	extras map[string]json.RawMessage
}

// fireAfter calls the after hooks of the steps that fire on this path, once the transaction has
// committed. It is detached from the call: the caller has what it asked for, and a cancelled call
// must not drop side effects the write already earned.
func (e *Executor) fireAfter(ctx context.Context, id Identity, works []stepWork, written [][]writtenRow) {
	ctx = context.WithoutCancel(ctx)
	type fire struct {
		w    stepWork
		rows []writtenRow
	}
	var fires []fire
	for i, w := range works {
		if e.firesHere(ctx, id, w) {
			fires = append(fires, fire{w, written[i]})
		}
	}
	if len(fires) == 0 {
		return
	}
	e.pending.Add(1)
	go func() {
		defer e.pending.Done()
		for _, f := range fires {
			e.fireStep(ctx, id, f.w, f.rows)
		}
	}()
}

func (e *Executor) fireStep(ctx context.Context, id Identity, w stepWork, rows []writtenRow) {
	req := bearerRequest(ctx, id, httpMethod(w.step.Op), w.step.Table.path())
	switch w.step.Op {
	case OpInsert:
		e.runner.After(req, w.target, rowsBody(w.rows), "", keysOf(w.step.Table, rows), id.Depth)
		return
	case OpDelete:
		// The rows are gone, so the hook is told the filter and no rows, as REST tells it.
		for _, row := range w.rows {
			e.runner.After(req, w.target, nil, filterOf(row.Match), nil, id.Depth)
		}
		return
	}
	for i, row := range w.rows {
		if len(row.Fields) == 0 {
			continue
		}
		one := []writtenRow{rows[i]}
		e.runner.After(req, w.target, rowBody(OpUpdate, row.Fields), filterOf(row.Match), keysOf(w.step.Table, one), id.Depth)
	}
}

func rowsBody(rows []Row) []byte {
	all := make([]json.RawMessage, len(rows))
	for i, row := range rows {
		all[i], _ = json.Marshal(row.Fields)
	}
	body, _ := json.Marshal(all)
	return body
}

// keysOf is the primary key of each written row as PostgREST filter text, or nil when the table has
// none or a row did not give it back, so the runner derives them from the body instead.
func keysOf(t Table, rows []writtenRow) []map[string]string {
	if len(t.Key) == 0 {
		return nil
	}
	out := make([]map[string]string, len(rows))
	for i, r := range rows {
		key := make(map[string]string, len(t.Key))
		for _, col := range t.Key {
			text, ok := jsonText(r.extras[extraKey+col])
			if !ok {
				return nil
			}
			key[col] = text
		}
		out[i] = key
	}
	return out
}
