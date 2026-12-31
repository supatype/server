package modelhooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/recordkey"
	"github.com/supatype/server/internal/utilities"
)

// Publishing a draft is an update of the model's live row, made by a database function rather than
// by a PATCH, so the request never names the table in its path and the REST rules cannot see it.
// This file is how a publish gets the same hooks and validators an ordinary update gets.
//
// What they are shown is the snapshot the function is about to copy onto the live row: the version
// the call names, else the newest, read as the caller so row level security decides what they see,
// exactly as the function's own read does.

const (
	// publishPath is the call, relative to the REST mount.
	publishPath = "/rpc/publish"
	// unpublishPath is the call that takes locales offline, which is also an update of the live row.
	unpublishPath = "/rpc/unpublish"
	// schedulePath is the call that schedules a draft to be published.
	schedulePath = "/rpc/schedule_publish"
	// createPath and createManyPath are the calls that insert a new record of a model with drafts.
	createPath     = "/rpc/create_record"
	createManyPath = "/rpc/create_records"
	// publishProfile is the schema the publish function lives in. A function of the same name in
	// any other schema is somebody else's and is left alone.
	publishProfile = "supatype"
)

// lifecycleKind is which of the managed functions a call is.
type lifecycleKind int

const (
	kindPublish lifecycleKind = iota
	kindUnpublish
	// kindSchedule records an intent to publish a draft later, which the scheduler acts on as the job's
	// owner, past every hook. Nothing goes live in the call itself.
	kindSchedule
	// kindCreate and kindCreateMany insert the live row of a model with drafts, as one record or several.
	kindCreate
	kindCreateMany
	// kindSaveDrafts saves drafts and can publish them in the same call.
	kindSaveDrafts
	// kindIncrement adds to the number columns of one record in a single statement.
	kindIncrement
)

// cleanCallPath is the path with doubled slashes, a trailing slash and dot segments removed, so that
// `/rpc/increment/` and `//rpc/increment` are recognised as the call they may also reach. The mount
// strips its prefix without touching the rest, so the slashes arrive here exactly as the client sent them.
func cleanCallPath(p string) string {
	return path.Clean("/" + p)
}

// lifecycleCall reports whether the request is a call to one of the managed functions that write a
// model's live row or schedule it to be written.
func lifecycleCall(req *http.Request) (lifecycleKind, bool) {
	if req.Method != http.MethodPost ||
		!strings.EqualFold(strings.TrimSpace(req.Header.Get("Content-Profile")), publishProfile) {
		return 0, false
	}
	switch cleanCallPath(req.URL.Path) {
	case publishPath:
		return kindPublish, true
	case unpublishPath:
		return kindUnpublish, true
	case schedulePath:
		return kindSchedule, true
	case createPath:
		return kindCreate, true
	case createManyPath:
		return kindCreateMany, true
	case saveDraftsPath:
		return kindSaveDrafts, true
	case incrementPath:
		return kindIncrement, true
	}
	return 0, false
}

// publishArgs is the part of a publish call the hooks need.
type publishArgs struct {
	table    string
	recordID string
	// recordKey names a record of a model with a several-field key, by key column. Nil for a one-field key.
	recordKey map[string]string
	version   *int
	// locales is the argument as sent, nil when absent: what an unpublish tells its hook.
	locales json.RawMessage
}

// parseCallObject reads the arguments of a managed call as a JSON object and the text model_table in
// it, matching names exactly as PostgREST does. what names the arguments in the error.
func parseCallObject(body []byte, what string) (map[string]json.RawMessage, string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return nil, "", errors.New(what + " must be a JSON object")
	}
	table, ok := keyText(raw["model_table"])
	if !ok {
		return nil, "", errors.New("model_table is missing")
	}
	return raw, table, nil
}

// checkCallEnvelope refuses a call whose body or arguments PostgREST could read some other way than
// this server does: a content type other than application/json (a missing one is JSON), since
// PostgREST also takes form and CSV bodies, a params= preference, which reads an array as a call per
// element, or a columns parameter, which changes which arguments PostgREST keeps.
func checkCallEnvelope(req *http.Request) error {
	if contentType := req.Header.Get("Content-Type"); contentType != "" {
		if mediaType, _, err := mime.ParseMediaType(contentType); err != nil || mediaType != "application/json" {
			return errors.New("the body must be sent as application/json")
		}
	}
	if prefersParams(req) {
		return errors.New("a params preference changes how the arguments are read")
	}
	if req.URL != nil && req.URL.Query().Has("columns") {
		return errors.New("a columns parameter changes how the arguments are read")
	}
	return nil
}

// prefersParams reports whether any Prefer header carries a params= preference.
func prefersParams(req *http.Request) bool {
	for _, value := range req.Header.Values("Prefer") {
		for _, token := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
			if strings.HasPrefix(strings.ToLower(token), "params=") {
				return true
			}
		}
	}
	return false
}

// managedCall is a managed call the project has hooks or validators for: its body, buffered, and what
// the project declares.
type managedCall struct {
	body     []byte
	declared map[string]TableHooksView
	fields   map[string]TableValidatorsView
	via      string
	log      *logrus.Entry
}

// openManagedCall is how every managed call starts. It returns a nil call when the project declares
// no hook or validator, which the caller passes on untouched. Otherwise it buffers the body under the
// cap and puts it back for whoever reads next. ok is false when the answer has been written.
func (h *hookHandler) openManagedCall(w http.ResponseWriter, req *http.Request, via string) (call *managedCall, ok bool) {
	declared, fields := declaredFor(req, h.opts.Hooks, h.opts.Validators)
	if len(declared) == 0 && len(fields) == 0 {
		return nil, true
	}
	log := logrus.WithFields(logrus.Fields{"component": "model_hook", "operation": string(OpUpdate), "via": via})
	body, ok := readBody(w, req, h.maxBody, log)
	if !ok {
		return nil, false
	}
	restore(req, body)
	return &managedCall{body: body, declared: declared, fields: fields, via: via, log: log}, true
}

// refuseUnreadable answers a call whose arguments this server cannot read. It is a call it cannot
// check, and the database may still read it (PostgREST also takes form-encoded arguments), so it is
// refused rather than passed on.
func refuseUnreadable(w http.ResponseWriter, log *logrus.Entry, what string, err error) {
	log.WithError(err).Info(what + " unreadable; refusing the call")
	utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"message": "Could not read the " + what + ": " + err.Error()})
}

// ref is the record the call names, as a draft read needs it.
func (a publishArgs) ref() RecordRef { return RecordRef{ID: a.recordID, Key: a.recordKey} }

// parsePublishArgs reads the call's arguments. Names are matched exactly, as PostgREST matches them,
// and values the way PostgREST coerces them, so a version sent as "3" is read as 3: a reading
// stricter than the database's would let a call the function accepts slip past the hooks.
func parsePublishArgs(body []byte, kind lifecycleKind) (publishArgs, error) {
	raw, table, err := parseCallObject(body, "publish arguments")
	if err != nil {
		return publishArgs{}, err
	}
	args := publishArgs{table: table, locales: raw["locales"]}
	id, key, err := parseRecordRef(raw)
	if err != nil {
		return publishArgs{}, err
	}
	args.recordID, args.recordKey = id, key
	if v, present := raw["version"]; present && kind != kindUnpublish && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		text, ok := keyText(v)
		n, err := strconv.Atoi(text)
		if !ok || err != nil {
			return publishArgs{}, errors.New("version is not a whole number")
		}
		args.version = &n
	}
	return args, nil
}

// parseRecordRef reads which record the call names: exactly one of record_id (a one-field key) and
// record_key (an object of every key field, by column). Both, or neither, is unreadable: a call that
// names the record twice could show a hook one record and have the database act on another.
func parseRecordRef(raw map[string]json.RawMessage) (id string, key map[string]string, err error) {
	rawID, hasID := raw["record_id"]
	rawKey, hasKey := raw["record_key"]
	switch err := recordkey.Choose(hasID, hasKey); {
	case errors.Is(err, recordkey.ErrBoth):
		return "", nil, errors.New("send record_id or record_key, not both")
	case hasKey:
		key, err = recordkey.Parse(rawKey)
		return "", key, recordKeyProblem(err)
	}
	id, ok := keyText(rawID)
	if !ok {
		return "", nil, errors.New("record_id or record_key is missing")
	}
	return id, nil, nil
}

// recordKeyProblem words what recordkey.Parse refused, or is nil when it refused nothing.
func recordKeyProblem(err error) error {
	var part *recordkey.PartError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &part):
		return errors.New("record_key." + part.Column + " must be a string or a number")
	}
	return errors.New("record_key must be a JSON object")
}

// serveLifecycle runs the hooks a publish or unpublish owes before letting it through.
func (h *hookHandler) serveLifecycle(w http.ResponseWriter, req *http.Request, kind lifecycleKind) {
	if kind == kindIncrement {
		h.serveIncrement(w, req)
		return
	}
	if kind == kindSaveDrafts {
		if !h.refuseSaveAndPublish(w, req) {
			h.next.ServeHTTP(w, req)
		}
		return
	}
	if kind == kindCreate || kind == kindCreateMany {
		h.serveCreate(w, req, kind)
		return
	}
	call, ok := h.openManagedCall(w, req, viaOf(kind))
	if !ok {
		return
	}
	if call == nil {
		h.next.ServeHTTP(w, req)
		return
	}
	body, log := call.body, call.log
	if err := checkCallEnvelope(req); err != nil {
		refuseUnreadable(w, log, "publish arguments", err)
		return
	}
	args, err := parsePublishArgs(body, kind)
	if err != nil {
		refuseUnreadable(w, log, "publish arguments", err)
		return
	}
	target := targetFor(args.table, OpUpdate, call.declared, call.fields)
	if !target.HasWork() {
		h.next.ServeHTTP(w, req)
		return
	}
	columns := h.keyColumns(req, args.table)
	if !checkRecordKey(w, args, columns, log) {
		return
	}
	target.named = true
	target.filter = publishFilter(columns, args)
	if kind == kindUnpublish {
		// No new data goes live, so there is nothing for a field rule to judge.
		target.unpublish, target.Validators, target.ValidatorFields = true, nil, nil
		if target.Before == nil && target.After == nil {
			h.next.ServeHTTP(w, req)
			return
		}
	}
	log = hookLog(target).WithField("via", viaOf(kind))
	if !h.checkPublish(w, req, target, args, log) {
		return
	}
	restore(req, body)
	if kind == kindSchedule {
		// Nothing goes live yet, so there is no after hook to run: the publish the scheduler makes later
		// is the change.
		h.next.ServeHTTP(w, req)
		return
	}
	described := req.Clone(req.Context())
	described.URL.RawQuery = target.filter
	h.forwardAs(w, req, described, target, nil, log, hookDepth(req))
}

// viaOf names the call for the log.
func viaOf(kind lifecycleKind) string {
	switch kind {
	case kindUnpublish:
		return "rpc/unpublish"
	case kindSchedule:
		return "rpc/schedule_publish"
	case kindCreate:
		return "rpc/create_record"
	case kindCreateMany:
		return "rpc/create_records"
	case kindIncrement:
		return "rpc/increment"
	}
	return "rpc/publish"
}

// unpublishPatch describes an unpublish to a hook: the locales being taken offline, null for all.
func unpublishPatch(args publishArgs) []byte {
	locales := bytes.TrimSpace(args.locales)
	if len(locales) == 0 {
		locales = []byte("null")
	}
	return append(append([]byte(`{"locales":`), locales...), '}')
}

// checkPublish runs what the table owes a publish against the draft, reporting whether the publish
// may go on. When it may not, the answer has been written.
func (h *hookHandler) checkPublish(w http.ResponseWriter, req *http.Request, target Target, args publishArgs, log *logrus.Entry) bool {
	depth := hookDepth(req)
	if refuseTooDeep(w, target, depth) {
		return false
	}
	if target.unpublish {
		return h.beforePublish(w, req, target, unpublishPatch(args), log, depth)
	}
	data, found, ok := h.loadDraft(w, req, args, log)
	if !ok {
		return false
	}
	if !found {
		if args.version != nil {
			log.WithField("version", *args.version).Info("named version not found; refusing the call")
			utilities.WriteJSON(w, http.StatusNotFound, map[string]string{
				"message": "The version named for this call was not found, so nothing was changed",
			})
			return false
		}
		return true
	}
	return h.beforePublish(w, req, target, data, log, depth)
}

// restore puts the buffered body back for whoever reads it next.
func restore(req *http.Request, body []byte) {
	req.Body = io.NopCloser(bytes.NewReader(body))
}

// loadDraft reads the snapshot. found is false when there is none to see, in which case the call
// goes on and the function refuses it for the same reason; ok is false when the answer was written.
func (h *hookHandler) loadDraft(w http.ResponseWriter, req *http.Request, args publishArgs, log *logrus.Entry) (data json.RawMessage, found, ok bool) {
	if h.opts.Drafts == nil {
		log.Error("no draft loader configured; refusing the publish")
		refuseUnchecked(w)
		return nil, false, false
	}
	data, err := h.opts.Drafts.Load(req, args.table, args.ref(), args.version)
	switch {
	case errors.Is(err, ErrNoDraft):
		return nil, false, true
	case err != nil:
		log.WithError(err).Error("could not read the draft to check it; refusing the publish")
		refuseUnchecked(w)
		return nil, false, false
	}
	return data, true, true
}

// refuseUnchecked answers a publish that could not be checked. Refused, not passed on: a hook that
// cannot run must not let through what the schema said to check.
func refuseUnchecked(w http.ResponseWriter) {
	utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{
		"message": "The draft could not be checked against this table's hooks, so the publish was not applied",
	})
}

// beforePublish runs the validators and the before hook on the draft, answering the client itself
// when either says no. It reports whether the publish may go on.
func (h *hookHandler) beforePublish(w http.ResponseWriter, req *http.Request, target Target, data []byte, log *logrus.Entry, depth int) bool {
	if len(target.Validators) > 0 && !runValidators(w, req, target, data, h.opts, log, depth) {
		return false
	}
	if target.Before == nil {
		return true
	}
	outcome, proceed := runBefore(w, req, target, data, h.opts, log, depth)
	if !proceed {
		return false
	}
	if outcome.Kind == OutcomeReplace {
		// A publish copies the saved snapshot as it is, so there is nowhere to put a change.
		log.Info("before hook asked to change the data of a publish; refusing it")
		utilities.WriteJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": changedDataMessage(target)})
		return false
	}
	return true
}

// publishFilter names the record being published the way an update's filter would, so the hook's
// previous() and an after hook's rows are about that record and not the whole table. Empty when the
// table's key is not known, or is several columns and the call named it by id.
func publishFilter(columns []string, args publishArgs) string {
	switch {
	case args.recordKey != nil && recordkey.Names(columns, args.recordKey):
		q := url.Values{}
		for _, c := range columns {
			q.Set(c, "eq."+args.recordKey[c])
		}
		return q.Encode()
	case args.recordKey == nil && len(columns) == 1:
		return url.Values{columns[0]: {"eq." + args.recordID}}.Encode()
	}
	return ""
}

// checkRecordKey refuses a call whose way of naming the record does not fit the table's key, or whose
// key cannot be checked, reporting whether it may go on. Without it a partial key would show the hook
// the draft of a different record.
func checkRecordKey(w http.ResponseWriter, args publishArgs, columns []string, log *logrus.Entry) bool {
	switch {
	case len(columns) == 0 && args.recordKey == nil:
		return true
	case len(columns) == 0:
		log.WithField("table", args.table).Error("record_key sent for a table whose key is unknown; refusing the publish")
		utilities.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{
			"message": "The record's key could not be checked against this table's hooks, so the publish was not applied",
		})
		return false
	}
	message := keyShapeProblem(args, columns)
	if message != "" {
		utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"message": "Could not read the publish arguments: " + message})
	}
	return message == ""
}

// keyShapeProblem says what is wrong with how the call names its record, given the table's key, or
// returns "" when it fits.
func keyShapeProblem(args publishArgs, columns []string) string {
	switch {
	case len(columns) > 1 && args.recordKey == nil:
		return args.table + " is keyed on " + joinFields(columns) + ": send record_key, not record_id"
	case len(columns) == 1 && args.recordKey != nil:
		return args.table + " is keyed on one field (" + columns[0] + "): send record_id, not record_key"
	case args.recordKey != nil && !recordkey.Names(columns, args.recordKey):
		return "record_key must name every key field of " + args.table + " (" + strings.Join(columns, ", ") + ") and nothing else"
	}
	return ""
}

// joinFields lists names the way a sentence does: "org and seat", "a, b and c".
func joinFields(names []string) string {
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " and " + names[last]
}

// keyColumns is the table's whole key, in order, from its shape or else the callback's map.
func (h *hookHandler) keyColumns(req *http.Request, table string) []string {
	if a := h.opts.AfterRows; a != nil && a.Shapes != nil {
		if shape, known := a.Shapes(req)(table); known && len(shape.PrimaryKey) > 0 {
			return shape.PrimaryKey
		}
	}
	if c := h.opts.Callback; c != nil {
		return c.keyFor(req, table)
	}
	return nil
}

// changedDataMessage says why a hook's changed data cannot be used.
func changedDataMessage(target Target) string {
	if target.unpublish {
		return "A before-change hook asked to change the data, which an unpublish cannot do because it only takes content offline. The unpublish was not applied"
	}
	return "A before-change hook asked to change the data, which a publish cannot do because it puts the saved draft live as it is. The publish was not applied"
}
