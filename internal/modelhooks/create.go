package modelhooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/utilities"
)

// create_record and create_records insert the live row of a model with drafts, by a database
// function rather than by a POST, so the request never names the table in its path and the REST
// rules cannot see it. This file gives them what an ordinary insert gets: the table's validators and
// before-change hook, run on the records as sent, with operation insert.
//
// An after-change hook is not run here. The live row's insert is delivered to it by the change-log
// listener, as it is for every writer; this middleware fires one itself only for a write whose
// response carries the rows, which these calls' answers (the drafts they made) do not.

// createArgs is the part of a create call the hooks need.
type createArgs struct {
	table string
	// fields is the call's arguments, kept so a replaced record can be put back in them.
	fields map[string]json.RawMessage
	// data is the record, or for create_records the array of them, as the hooks are shown them.
	data []byte
}

// parseCreateArgs reads a create call. Names are matched exactly, as PostgREST matches them. A body
// this server cannot read, or whose data is not what the function takes, is a call it cannot check
// and the database might still accept, so it is refused rather than passed on.
func parseCreateArgs(body []byte, many bool) (createArgs, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return createArgs{}, errors.New("create arguments must be a JSON object")
	}
	table, ok := keyText(fields["model_table"])
	if !ok {
		return createArgs{}, errors.New("model_table is missing")
	}
	data := bytes.TrimSpace(fields["data"])
	if !many && (len(data) == 0 || bytes.Equal(data, []byte("null"))) {
		// The function reads an absent record as an empty one.
		data = []byte("{}")
	}
	if !recordsShape(data, many) {
		if many {
			return createArgs{}, errors.New("data must be an array of objects")
		}
		return createArgs{}, errors.New("data must be an object")
	}
	return createArgs{table: table, fields: fields, data: data}, nil
}

// recordsShape reports whether data is one object, or for many an array of objects.
func recordsShape(data []byte, many bool) bool {
	if !many {
		var one map[string]json.RawMessage
		return json.Unmarshal(data, &one) == nil && one != nil
	}
	var records []map[string]json.RawMessage
	if json.Unmarshal(data, &records) != nil {
		return false
	}
	for _, r := range records {
		if r == nil {
			return false
		}
	}
	return true
}

// serveCreate runs the hooks a create_record or create_records call owes before letting it through.
func (h *hookHandler) serveCreate(w http.ResponseWriter, req *http.Request, kind lifecycleKind) {
	declared, fields := declaredFor(req, h.opts.Hooks, h.opts.Validators)
	if len(declared) == 0 && len(fields) == 0 {
		h.next.ServeHTTP(w, req)
		return
	}
	log := logrus.WithFields(logrus.Fields{"component": "model_hook", "operation": string(OpInsert), "via": viaOf(kind)})
	if err := checkCallEnvelope(req); err != nil {
		refuseUnreadable(w, log, "create arguments", err)
		return
	}
	body, ok := h.admittedBody(w, req, log)
	if !ok {
		return
	}
	many := kind == kindCreateMany
	args, err := parseCreateArgs(body, many)
	if err != nil {
		log.WithError(err).Info("create arguments unreadable; refusing the create")
		utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"message": "Could not read the create arguments: " + err.Error()})
		return
	}
	target := targetFor(args.table, OpInsert, declared, fields)
	if !target.HasWork() {
		restore(req, body)
		h.next.ServeHTTP(w, req)
		return
	}
	depth := hookDepth(req)
	if refuseTooDeep(w, target, depth) {
		return
	}
	log = hookLog(target).WithField("via", viaOf(kind))
	if body, ok = h.beforeCreate(w, req, target, args, body, many, log, depth); !ok {
		return
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	h.next.ServeHTTP(w, req)
}

// beforeCreate runs the validators and then the before hook on the records, and returns the body to
// forward, with the hook's records in it when it changed them. It reports false when it answered the
// client instead.
func (h *hookHandler) beforeCreate(
	w http.ResponseWriter, req *http.Request, target Target, args createArgs, body []byte, many bool, log *logrus.Entry, depth int,
) ([]byte, bool) {
	if refusal := h.opts.refused(req, target); refusal != nil {
		refusal.write(w)
		return nil, false
	}
	// Validators run first, as for a REST write: they judge what arrived, not what a hook made of it.
	if len(target.Validators) > 0 && !runValidators(w, req, target, args.data, h.opts, log, depth) {
		return nil, false
	}
	if target.Before == nil {
		return body, true
	}
	outcome, proceed := runBefore(w, req, target, args.data, h.opts, log, depth)
	if !proceed {
		return nil, false
	}
	if outcome.Kind != OutcomeReplace {
		return body, true
	}
	replaced, ok := replacementRecords(outcome.Body, many)
	if !ok {
		log.Info("before hook returned records the create cannot use; refusing it")
		utilities.WriteJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"message": "A before-change hook returned a different number of records than the create was given, so the create was not applied",
		})
		return nil, false
	}
	args.fields["data"] = replaced
	// Every member was read from JSON or checked as JSON above, so the call always encodes again.
	out, _ := json.Marshal(args.fields)
	return out, true
}

// replacementRecords is what a hook's rows become in the call: for create_records the array itself,
// for create_record the one record, which the hook must have returned as one row.
func replacementRecords(rows []byte, many bool) (json.RawMessage, bool) {
	rows = bytes.TrimSpace(rows)
	if many {
		return rows, recordsShape(rows, true)
	}
	if recordsShape(rows, false) {
		return rows, true
	}
	var list []json.RawMessage
	if json.Unmarshal(rows, &list) != nil || len(list) != 1 || !recordsShape(list[0], false) {
		return nil, false
	}
	return list[0], true
}
