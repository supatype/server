package modelhooks

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/supatype/server/internal/utilities"
)

// saveDraftsPath is the call behind the client's update on a drafts model. With publish set it
// saves each record as a draft and puts that version live in the same transaction, which would run
// the update with none of the before hooks or validators the table owes it. Without publish it
// only writes drafts, which are not the live row, so it needs no check.
const saveDraftsPath = "/rpc/save_drafts"

// saveDraftsPublishMessage tells the caller how to get the same result with the hooks run.
const saveDraftsPublishMessage = "This model has before-change hooks or field validators, which a save that publishes in the same call cannot run. " +
	"Save the draft, then publish it separately so the hooks run. Nothing was saved"

// asksToPublish reports whether a save_drafts call has publish set to true, read the way PostgREST
// coerces a boolean argument: a JSON true, or the text and numbers Postgres reads as true.
func asksToPublish(raw json.RawMessage) bool {
	text, ok := keyText(raw)
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "t", "tr", "tru", "true", "y", "ye", "yes", "on", "1":
		return true
	}
	return false
}

// refuseSaveAndPublish reports whether the call was refused: a save_drafts that publishes a model
// that has a before-change hook or any field validator. The answer has been written when it was.
func (h *hookHandler) refuseSaveAndPublish(w http.ResponseWriter, req *http.Request) bool {
	call, ok := h.openManagedCall(w, req, "rpc/save_drafts")
	if !ok {
		return true
	}
	if call == nil {
		return false
	}
	declared, fields, log := call.declared, call.fields, call.log
	// A call this server cannot read is one it cannot check, and a publish inside it must not skip the hooks.
	err := checkCallEnvelope(req)
	var raw map[string]json.RawMessage
	if err == nil && (json.Unmarshal(call.body, &raw) != nil || raw == nil) {
		err = errors.New("save_drafts arguments must be a JSON object")
	}
	if err != nil {
		refuseUnreadable(w, log, "save_drafts arguments", err)
		return true
	}
	if !asksToPublish(raw["publish"]) {
		return false
	}
	table, ok := keyText(raw["model_table"])
	if !ok {
		return false
	}
	target := targetFor(table, OpUpdate, declared, fields)
	if target.Before == nil && len(target.Validators) == 0 {
		return false
	}
	log.WithField("table", table).Info("save_drafts asked to publish a model with hooks; refusing it")
	utilities.WriteJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": saveDraftsPublishMessage})
	return true
}
