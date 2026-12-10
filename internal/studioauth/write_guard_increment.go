package studioauth

import (
	"encoding/json"
	"errors"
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
	table, deltas, err := readIncrementCall(body)
	if err != nil {
		return g.refuse(http.StatusBadRequest, "the request body must be a JSON object")
	}
	prot := g.tables[table]
	if tableUnprotected(prot) {
		return true
	}
	named := presentColumns(protectedColumns(prot), deltas)
	if len(named) == 0 {
		return true
	}
	sort.Strings(named)
	return g.refuse(http.StatusBadRequest, "Studio cannot add to "+strings.Join(named, ", ")+" on \""+table+
		"\": it is set by the database or by who created the record")
}

// readIncrementCall reads the table and the deltas of an increment. Keys are matched exactly, as
// PostgREST matches argument names: a struct would match them in any case and could read a different
// table from the one the function acts on. An absent key leaves its value empty.
func readIncrementCall(body []byte) (table string, deltas map[string]json.RawMessage, err error) {
	var call map[string]json.RawMessage
	if err = json.Unmarshal(body, &call); err != nil || call == nil {
		return "", nil, errors.New("not an object")
	}
	if raw, ok := call["model_table"]; ok {
		if err = json.Unmarshal(raw, &table); err != nil {
			return "", nil, err
		}
	}
	if raw, ok := call["deltas"]; ok {
		if err = json.Unmarshal(raw, &deltas); err != nil {
			return "", nil, err
		}
	}
	return table, deltas, nil
}
