package studioauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/supatype/server/internal/studiobootstrap"
)

var errNotRows = errors.New("a write to this table must be a JSON object or a list of JSON objects")

// created rewrites an insert body: owner columns become the caller's id and database-filled
// columns are dropped (fillCreate). A body that is not JSON rows is refused, because forwarding
// one the guard could not read would forward whatever it said.
func (g writeGuard) created(body []byte, prot studiobootstrap.TableProtection) ([]byte, bool) {
	out, err := rewriteCreate(body, prot, g.sub)
	if err != nil {
		return nil, g.refuse(http.StatusBadRequest, err.Error())
	}
	return out, true
}

// rpcCreated rewrites the `data` of create_record and create_records the same way.
func (g writeGuard) rpcCreated(body []byte) ([]byte, bool) {
	var call map[string]json.RawMessage
	if err := json.Unmarshal(body, &call); err != nil || call == nil {
		return nil, g.refuse(http.StatusBadRequest, "the request body must be a JSON object")
	}
	var table string
	_ = json.Unmarshal(call["model_table"], &table)
	prot := g.tables[table]
	if tableUnprotected(prot) || len(call["data"]) == 0 {
		return body, true
	}
	data, err := rewriteCreate(call["data"], prot, g.sub)
	if err != nil {
		return nil, g.refuse(http.StatusBadRequest, err.Error())
	}
	call["data"] = data
	out, err := json.Marshal(call)
	if err != nil {
		return nil, g.refuse(http.StatusBadRequest, "could not rewrite the request body")
	}
	return out, true
}

// rewriteCreate applies fillCreate to one row or to each row of a list.
func rewriteCreate(body []byte, prot studiobootstrap.TableProtection, sub string) ([]byte, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return body, nil
	}
	if trimmed[0] == '[' {
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &rows); err != nil {
			return nil, errNotRows
		}
		for _, row := range rows {
			if row == nil {
				return nil, errNotRows
			}
			fillCreate(row, prot, sub)
		}
		return json.Marshal(rows)
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &row); err != nil || row == nil {
		return nil, errNotRows
	}
	fillCreate(row, prot, sub)
	return json.Marshal(row)
}

// fillCreate drops the columns the database fills, then sets each owner column to the caller.
// The owners go last, so a key that is also an owner (a profile keyed by user id) is theirs.
func fillCreate(row map[string]json.RawMessage, prot studiobootstrap.TableProtection, sub string) {
	for _, column := range prot.Managed {
		delete(row, column)
	}
	if prot.KeyGenerated && prot.Key != "" {
		delete(row, prot.Key)
	}
	owner := mustMarshal(sub)
	for _, column := range prot.Owners {
		row[column] = owner
	}
}
