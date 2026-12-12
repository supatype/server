package txwrite

import (
	"encoding/json"
	"net/http"
	"slices"
)

// The codes the engine's write rules raise (Write-Rules-And-Aggregate-Versions-Plan section 8). The engine
// puts the code in the DETAIL of the error as JSON, and the code decides the answer, not the SQLSTATE: a
// PostgREST that does not honour PT codes still carries the DETAIL.
const (
	CodeVersionConflict = "version_conflict"
	CodeImmutableColumn = "immutable_column"
	CodeInheritMismatch = "inherit_mismatch"
	// CodeRecordNotVisible is a write to a versioned record its writer cannot read (DETAIL names the key),
	// and CodeParentNotVisible an inherited column whose parent row the writer cannot see (DETAIL names the
	// link column). Both are 42501 and answer 403.
	CodeRecordNotVisible = "record_not_visible"
	CodeParentNotVisible = "parent_not_visible"
)

// ruleCodes are the codes a write rule's DETAIL may carry.
var ruleCodes = []string{CodeVersionConflict, CodeImmutableColumn, CodeInheritMismatch, CodeRecordNotVisible, CodeParentNotVisible}

// versionConflictMessage is the sentence a version_conflict answer carries.
const versionConflictMessage = "The record changed since it was read."

// RuleDetail is the JSON the engine writes in the DETAIL of a write rule's error.
type RuleDetail struct {
	Code     string `json:"code"`
	Table    string `json:"table"`
	Key      string `json:"key"`
	Column   string `json:"column"`
	Expected string `json:"expected"`
	Current  string `json:"current"`
}

// ParseRuleDetail reads the DETAIL of a database error and reports whether it is one of the write
// rules' own. Anything else, including a DETAIL that is not JSON, is not.
func ParseRuleDetail(detail string) (RuleDetail, bool) {
	var d RuleDetail
	if detail == "" || json.Unmarshal([]byte(detail), &d) != nil {
		return RuleDetail{}, false
	}
	if !slices.Contains(ruleCodes, d.Code) {
		return RuleDetail{}, false
	}
	return d, true
}

// Status is the HTTP status the rule answers with: 409 for a stale save, 403 for a refused column.
func (d RuleDetail) Status() int {
	if d.Code == CodeVersionConflict {
		return http.StatusConflict
	}
	return http.StatusForbidden
}

// Error is the answer for the rule, naming the row it blames by key. message is the database's
// MESSAGE, which an immutable or inherit answer repeats and a conflict replaces with a fixed sentence.
func (d RuleDetail) Error(key, message string) *Error {
	e := &Error{Status: d.Status(), Code: d.Code, Key: key, Message: message}
	if d.Code == CodeVersionConflict {
		e.Message, e.Expected, e.Current = versionConflictMessage, d.Expected, d.Current
		return e
	}
	e.Column = d.Column
	if d.Code == CodeRecordNotVisible {
		e.Key = d.Key
	}
	return e
}

// RuleBody is the JSON every route answers a write rule with, the same from the nested route and from REST:
// code, message and, by rule, the versions or the column.
func (e *Error) RuleBody() map[string]string {
	body := map[string]string{"code": e.Code, "message": e.Message}
	switch e.Code {
	case CodeVersionConflict:
		body["expected_version"], body["current_version"] = e.Expected, e.Current
	case CodeRecordNotVisible:
		body["key"] = e.Key
	default:
		body["column"] = e.Column
	}
	return body
}

// IsRule says the error is one of the write rules' answers, which carry the body of RuleBody.
func (e *Error) IsRule() bool { return slices.Contains(ruleCodes, e.Code) }
