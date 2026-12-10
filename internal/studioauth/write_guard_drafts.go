package studioauth

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/supatype/server/internal/studiobootstrap"
)

// draftUnchanged applies the update check to create_draft and save_drafts, whose `data` is an
// update of the record named by `record_id` (or of each of `record_ids`), compared with that
// record's stored row.
func (g writeGuard) draftUnchanged(body []byte) bool {
	var call struct {
		Table     string            `json:"model_table"`
		RecordID  json.RawMessage   `json:"record_id"`
		RecordIDs []json.RawMessage `json:"record_ids"`
		Data      json.RawMessage   `json:"data"`
	}
	if err := json.Unmarshal(body, &call); err != nil {
		return g.refuse(http.StatusBadRequest, "the request body must be a JSON object")
	}
	prot := g.tables[call.Table]
	if tableUnprotected(prot) || len(call.Data) == 0 {
		return true
	}
	keys := prot.Keys
	if len(keys) == 0 {
		return g.refuse(http.StatusBadRequest, "cannot check a draft of \""+call.Table+"\": it has no key column")
	}
	if len(keys) > 1 {
		return g.refuse(http.StatusBadRequest, "cannot check a draft of \""+call.Table+"\": it is keyed on several columns, which drafts do not support yet")
	}
	ids := recordIDs(call.RecordID, call.RecordIDs)
	filter := url.Values{keys[0]: {keyFilter(ids)}}
	if !g.unchanged(call.Data, call.Table, prot, filter, "") {
		return false
	}
	return g.draftTargetsExist(call.Table, prot, keys[0], filter, call.Data, len(ids))
}

// recordIDs are the keys a drafts call names, as text.
func recordIDs(one json.RawMessage, many []json.RawMessage) []string {
	var ids []string
	if len(one) > 0 {
		ids = append(ids, rawText(one))
	}
	for _, id := range many {
		ids = append(ids, rawText(id))
	}
	return ids
}

var filterQuoter = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// keyFilter is the PostgREST filter that selects exactly these keys.
func keyFilter(ids []string) string {
	if len(ids) == 1 {
		return "eq." + ids[0]
	}
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = `"` + filterQuoter.Replace(id) + `"`
	}
	return "in.(" + strings.Join(quoted, ",") + ")"
}

// The drafts functions live in the `supatype` schema and the request's Content-Profile names it,
// but the model's own table is read in the default schema, never the function's.

// draftTargetsExist refuses a draft that sends protected columns for a record that is not there:
// there is no stored value to compare them with.
func (g writeGuard) draftTargetsExist(table string, prot studiobootstrap.TableProtection, key string, filter url.Values, data json.RawMessage, want int) bool {
	var patch map[string]json.RawMessage
	if json.Unmarshal(data, &patch) != nil || len(presentColumns(protectedColumns(prot), patch)) == 0 {
		return true
	}
	rows, ok := g.storedRows(table, filter, []string{key}, "")
	if !ok {
		return false
	}
	if len(rows) < want {
		return g.refuse(http.StatusBadRequest, "Studio cannot set protected columns on a record that does not exist")
	}
	return true
}
