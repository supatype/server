package modelhooks

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/utilities"
)

// incrementPath is the call behind the client's increment and decrement: one statement that adds
// to the number columns of one record. It is an update of that record made by a database function,
// so the REST rules cannot see it, and it takes no new values a before hook or a validator could
// judge or change. It is therefore refused where either would apply, never run without them.
const incrementPath = "/rpc/increment"

const (
	incrementBeforeMessage = "Adding to a number in one step cannot run this model's before-change hook, so nothing was changed. " +
		"Use an ordinary update instead, which runs the hook"
	incrementValidatorMessage = "Adding to a number in one step cannot run the validator on "
	incrementValidatorTail    = ", so nothing was changed. Use an ordinary update instead, which runs the validator"
)

// incrementArgs is the part of an increment call the hooks need.
type incrementArgs struct {
	table    string
	recordID string
	columns  []string
}

// parseIncrementArgs reads the call's arguments the way PostgREST would. Anything it cannot read is
// reported false and left for the database function to refuse for its own reasons.
func parseIncrementArgs(body []byte) (incrementArgs, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return incrementArgs{}, false
	}
	table, ok := keyText(raw["model_table"])
	if !ok {
		return incrementArgs{}, false
	}
	var deltas map[string]json.RawMessage
	if err := json.Unmarshal(raw["deltas"], &deltas); err != nil || deltas == nil {
		return incrementArgs{}, false
	}
	args := incrementArgs{table: table}
	args.recordID, _ = keyText(raw["record_id"])
	for column := range deltas {
		args.columns = append(args.columns, column)
	}
	sort.Strings(args.columns)
	return args, true
}

// incrementRefusal is the plain-words reason an increment of this model cannot run its hooks, or ""
// when it can go on: a before hook on the model, or a validator on a column the call adds to.
func incrementRefusal(target Target, columns []string) string {
	if target.Before != nil {
		return incrementBeforeMessage
	}
	var counted []string
	for _, column := range columns {
		if _, ok := target.Validators[column]; ok {
			counted = append(counted, column)
		}
	}
	if len(counted) == 0 {
		return ""
	}
	return incrementValidatorMessage + strings.Join(counted, ", ") + incrementValidatorTail
}

// serveIncrement refuses an increment the model's before hook or validators would have judged, and
// otherwise lets it through and runs the after hook as an update of the record.
func (h *hookHandler) serveIncrement(w http.ResponseWriter, req *http.Request) {
	declared, fields := declaredFor(req, h.opts.Hooks, h.opts.Validators)
	if len(declared) == 0 && len(fields) == 0 {
		h.next.ServeHTTP(w, req)
		return
	}
	log := logrus.WithFields(logrus.Fields{"component": "model_hook", "operation": string(OpUpdate), "via": viaOf(kindIncrement)})
	body, ok := readBody(w, req, h.maxBody, log)
	if !ok {
		return
	}
	restore(req, body)
	args, readable := parseIncrementArgs(body)
	if !readable {
		// Unreadable here is unreadable to the function too, which refuses it for its own reasons.
		h.next.ServeHTTP(w, req)
		return
	}
	target := targetFor(args.table, OpUpdate, declared, fields)
	if !target.HasWork() {
		h.next.ServeHTTP(w, req)
		return
	}
	depth := hookDepth(req)
	if refuseTooDeep(w, target, depth) {
		return
	}
	log = hookLog(target).WithField("via", viaOf(kindIncrement))
	if message := incrementRefusal(target, args.columns); message != "" {
		log.Info("increment of a model with a before hook or validator on a counted column; refusing it")
		utilities.WriteJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": message})
		return
	}
	// Nothing is left to run before the write, and the record is named by key for the after hook.
	target.Before, target.Validators, target.ValidatorFields = nil, nil, nil
	target.publish = true
	target.filter = h.publishFilter(req, publishArgs{table: args.table, recordID: args.recordID})
	described := req.Clone(req.Context())
	described.URL.RawQuery = target.filter
	h.forwardAs(w, req, described, target, nil, log, depth)
}
