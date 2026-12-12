package txwrite

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Error is an answer the gateway sends: a status, a stable code and what the caller may be told. It
// never carries SQL, a detail or a hint, because a unique violation's detail prints the conflicting
// value and a hint can name objects the caller cannot see.
type Error struct {
	Status int
	Code   string
	Key    string // the record to blame, when one is
	// Path names the row of the caller's request to blame (Row.Path), or is empty when the call as a
	// whole is at fault.
	Path       string `json:"path"`
	Field      string // a validator's field
	Constraint string // a constraint a conflict names, when it is not the upsert key
	Message    string
	RetryAfter int // seconds, for busy
	Max        int // the cap a too_many answer names
	// Column is the column an immutable_column or inherit_mismatch answer blames.
	Column string
	// Expected and Current are the versions a version_conflict answer names.
	Expected, Current string
	Body              []byte // a hook's own refusal body, passed on verbatim
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Code + ": " + e.Message
	}
	return e.Code
}

// The codes of design section 3.7.
const (
	CodeUnavailable   = "tx_path_unavailable"
	CodeBusy          = "busy"
	CodeTimeout       = "timeout"
	CodeConflict      = "conflict"
	CodeForbidden     = "forbidden"
	CodeNotFound      = "not_found"
	CodeInvalidRecord = "invalid_record"
	CodeInvalidInput  = "invalid_input"
	CodeToolFailed    = "tool_failed"
	CodeInternal      = "internal"

	// The codes the write path adds.
	CodeDuplicateKey    = "duplicate_key"
	CodeChanged         = "changed"
	CodeRefused         = "refused"
	CodeValidation      = "validation_failed"
	CodeHookUnavailable = "hook_unavailable"
	CodeHookInvalid     = "hook_invalid"
	CodeTooMany         = "too_many"
)

func errUnavailable(why string) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Code: CodeUnavailable, Message: why}
}

func errBusy() *Error {
	return &Error{Status: http.StatusServiceUnavailable, Code: CodeBusy, RetryAfter: 1}
}

func errNotFound(path string) *Error {
	return &Error{Status: http.StatusNotFound, Code: CodeNotFound, Path: path}
}

func errForbidden(path string) *Error {
	return &Error{Status: http.StatusForbidden, Code: CodeForbidden, Path: path}
}

func errTimeout() *Error {
	return &Error{Status: http.StatusGatewayTimeout, Code: CodeTimeout}
}

func errInvalidInput(msg string) *Error {
	return &Error{Status: http.StatusBadRequest, Code: CodeInvalidInput, Message: msg}
}

// mapMode says which table of design 3.7 an error is read against.
type mapMode int

const (
	// mapRead is a SQL tool: any database error the caller can act on is tool_failed.
	mapRead mapMode = iota
	// mapWrite is a bulk write: the database's class decides, and anything unclassified is ours.
	mapWrite
)

// MapError turns what the database or the context said into the answer, per design 3.7. An *Error
// passes through. key is the record to blame. upsertConstraint is the name of the constraint that
// backs the upsert key, so a 23505 on it is a plain conflict and one on any other constraint names it.
func MapError(err error, key, upsertConstraint string) *Error {
	return mapError(err, key, upsertConstraint, mapWrite)
}

func mapError(err error, key, upsertConstraint string, mode mapMode) *Error {
	var own *Error
	if errors.As(err, &own) {
		return own
	}
	var login *LoginError
	if errors.As(err, &login) {
		return errUnavailable("the data login is not allowed")
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return errTimeout()
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		if mode == mapRead {
			return &Error{Status: http.StatusBadRequest, Code: CodeToolFailed, Message: "the tool could not run"}
		}
		return &Error{Status: http.StatusInternalServerError, Code: CodeInternal}
	}
	switch pg.Code {
	// 53300: the login's own connection limit, which is the pool's size, so a connection another call has
	// not finished closing is a reason to retry, not a fault of ours.
	case "40001", "40P01", "55P03", "53300":
		return errBusy()
	case "57014":
		return errTimeout()
	}
	if mode == mapRead {
		// A tool's failure carries the primary message and nothing else: never pg.Detail, pg.Hint, the SQL
		// or a position (review L6). The message can still name an object ("permission denied for table x")
		// or, for a 22xxx cast error, echo a value, and a message the developer wrote with RAISE reaches the
		// agent as written. That is on purpose: it is how a tool tells the agent why it refused, and what a
		// developer raises is theirs to say.
		return &Error{Status: http.StatusBadRequest, Code: CodeToolFailed, Message: pg.Message}
	}
	return mapWriteState(pg, key, upsertConstraint)
}

func mapWriteState(pg *pgconn.PgError, key, upsertConstraint string) *Error {
	if rule, ok := ParseRuleDetail(pg.Detail); ok {
		return rule.Error(key, pg.Message)
	}
	switch {
	case pg.Code == "23505":
		e := &Error{Status: http.StatusConflict, Code: CodeConflict, Key: key}
		if pg.ConstraintName != upsertConstraint {
			e.Constraint = pg.ConstraintName
		}
		return e
	case pg.Code == "23503":
		return &Error{Status: http.StatusConflict, Code: CodeConflict, Key: key, Constraint: pg.ConstraintName}
	case pg.Code == "42501":
		return &Error{Status: http.StatusForbidden, Code: CodeForbidden, Key: key}
	case pg.Code == "23502", pg.Code == "23514", strings.HasPrefix(pg.Code, "22"):
		return &Error{Status: http.StatusBadRequest, Code: CodeInvalidRecord, Key: key, Message: pg.Message}
	}
	return &Error{Status: http.StatusInternalServerError, Code: CodeInternal, Key: key}
}
