package modelhooks

import (
	"encoding/json"
	"errors"
	"fmt"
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
	incrementValidatorFormat = "Adding to a number in one step cannot run the validator on %s, so nothing was changed. " +
		"Use an ordinary update instead, which runs the validator"
	incrementArgsName = "increment arguments"
)

// incrementArgs is the part of an increment call the hooks need.
type incrementArgs struct {
	table    string
	recordID string
	columns  []string
}

// readIncrement reads the call the way PostgREST would and refuses what it cannot be sure of: a call
// this server cannot check is an error, never a pass-through.
func readIncrement(req *http.Request, body []byte) (map[string]json.RawMessage, string, error) {
	if err := checkCallEnvelope(req); err != nil {
		return nil, "", err
	}
	return parseCallObject(body, incrementArgsName)
}

// incrementColumns are the columns the call adds to, sorted, read from its deltas object.
func incrementColumns(raw map[string]json.RawMessage) ([]string, error) {
	var deltas map[string]json.RawMessage
	if err := json.Unmarshal(raw["deltas"], &deltas); err != nil || deltas == nil {
		return nil, errors.New("deltas must be a JSON object")
	}
	columns := make([]string, 0, len(deltas))
	for column := range deltas {
		columns = append(columns, column)
	}
	sort.Strings(columns)
	return columns, nil
}

// validatorRefusal is the plain-words reason an increment cannot run a validator on a column it adds
// to, or "" when none is on one.
func validatorRefusal(target Target, columns []string) string {
	var counted []string
	for _, column := range columns {
		if _, ok := target.Validators[column]; ok {
			counted = append(counted, column)
		}
	}
	if len(counted) == 0 {
		return ""
	}
	return fmt.Sprintf(incrementValidatorFormat, strings.Join(counted, ", "))
}

// refuseIncrement answers an increment whose hooks cannot run, with the reason.
func refuseIncrement(w http.ResponseWriter, log *logrus.Entry, message string) {
	log.Info("increment of a model with a before hook or validator on a counted column; refusing it")
	utilities.WriteJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": message})
}

// judgeIncrement decides whether an increment may go on, reading the call as strictly as it must and
// refusing a before hook as soon as the table reads. When it may not, the answer has been written.
func (h *hookHandler) judgeIncrement(w http.ResponseWriter, req *http.Request, call *managedCall) (incrementArgs, Target, bool) {
	raw, table, err := readIncrement(req, call.body)
	if err != nil {
		refuseUnreadable(w, call.log, incrementArgsName, err)
		return incrementArgs{}, Target{}, false
	}
	target := targetFor(table, OpUpdate, call.declared, call.fields)
	log := hookLog(target).WithField("via", viaOf(kindIncrement))
	if target.HasWork() && refuseTooDeep(w, target, hookDepth(req)) {
		return incrementArgs{}, target, false
	}
	if target.Before != nil {
		refuseIncrement(w, log, incrementBeforeMessage)
		return incrementArgs{}, target, false
	}
	columns, err := incrementColumns(raw)
	if err != nil {
		refuseUnreadable(w, log, incrementArgsName, err)
		return incrementArgs{}, target, false
	}
	if message := validatorRefusal(target, columns); message != "" {
		refuseIncrement(w, log, message)
		return incrementArgs{}, target, false
	}
	recordID, _ := keyText(raw["record_id"])
	return incrementArgs{table: table, recordID: recordID, columns: columns}, target, true
}

// serveIncrement refuses an increment the model's before hook or validators would have judged, and
// otherwise lets it through and runs the after hook as an update of the record.
func (h *hookHandler) serveIncrement(w http.ResponseWriter, req *http.Request) {
	call, ok := h.openManagedCall(w, req, viaOf(kindIncrement))
	if !ok {
		return
	}
	if call == nil {
		h.next.ServeHTTP(w, req)
		return
	}
	args, target, ok := h.judgeIncrement(w, req, call)
	if !ok {
		return
	}
	if !target.HasWork() {
		h.next.ServeHTTP(w, req)
		return
	}
	// Nothing is left to run before the write, and the record is named by key for the after hook.
	target.Before, target.Validators, target.ValidatorFields = nil, nil, nil
	target.named = true
	target.filter = publishFilter(h.keyColumns(req, args.table), publishArgs{table: args.table, recordID: args.recordID})
	described := req.Clone(req.Context())
	described.URL.RawQuery = target.filter
	h.forwardAs(w, req, described, target, nil, hookLog(target).WithField("via", call.via), hookDepth(req))
}
