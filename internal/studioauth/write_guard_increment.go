package studioauth

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
)

// incrementUnchanged applies the update rule to increment, whose `deltas` add to columns of the
// record `record_id` of `model_table`. An add is a real change to the stored value, so any
// protected column named in `deltas` is refused, naming it, as an update that changes it is. It is
// never stripped as a create would be: the call would answer success for a column it left alone.
// One protected column refuses the whole call, whatever else it adds to.
func (g writeGuard) incrementUnchanged(body []byte) bool {
	var call struct {
		Table  string                     `json:"model_table"`
		Deltas map[string]json.RawMessage `json:"deltas"`
	}
	if err := json.Unmarshal(body, &call); err != nil {
		return g.refuse(http.StatusBadRequest, "the request body must be a JSON object")
	}
	prot := g.tables[call.Table]
	if tableUnprotected(prot) {
		return true
	}
	named := presentColumns(protectedColumns(prot), call.Deltas)
	if len(named) == 0 {
		return true
	}
	sort.Strings(named)
	return g.refuse(http.StatusBadRequest, "Studio cannot add to "+strings.Join(named, ", ")+" on \""+call.Table+
		"\": it is set by the database or by who created the record")
}
