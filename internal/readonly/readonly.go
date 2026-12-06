// Package readonly translates Postgres's read-only refusal (SQLSTATE 25006) into the one answer a
// customer's app, the CLI and Studio all see.
//
// On Supatype Cloud a Free project that stays over its database allowance is made read-only by the
// control plane: it sets default_transaction_read_only on the logins a customer write arrives as, so
// a write fails in Postgres with 25006. The control plane's own refusal of the same state is a 403
// database_limit_reached (writesBlockedRefusal in supatype-cloud); this package answers the same
// status and code, so a client handles one shape.
//
// The gateway has no signal that a project is blocked, and 25006 has other causes (a standby, a
// session that set itself read-only), so the message states only what is certain. Callers apply the
// translation in managed mode only: a self-hosted server never gets a Cloud message.
package readonly

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// SQLState is read_only_sql_transaction.
	SQLState = pgerrcode.ReadOnlySQLTransaction
	// Code is the error code of the refusal, the control plane's own.
	Code = "database_limit_reached"
	// Status is the HTTP status of the refusal, the control plane's own.
	Status = http.StatusForbidden
	// Message is true whatever made the database read-only.
	Message = "The database is read-only, so this write was refused. On Supatype Cloud this means the " +
		"project is over its database allowance: delete data to get back under it, or upgrade."

	// maxErrorBody is the largest upstream error body read to look for the SQLSTATE. A larger one is
	// passed on untouched: PostgREST's errors are a few hundred bytes.
	maxErrorBody = 64 << 10
)

// Body is the JSON of the refusal, the shape the control plane answers.
// Code repeats Error under the key the SDK reads an error code from.
type Body struct {
	Error      string `json:"error"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	StatusCode int    `json:"statusCode"`
}

// Refusal is the body to send with Status.
func Refusal() Body {
	return Body{Error: Code, Code: Code, Message: Message, StatusCode: Status}
}

// IsError reports whether err is Postgres refusing a write because the transaction is read-only.
func IsError(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == SQLState
}

// RewriteResponse is a reverse proxy's response hook for a PostgREST upstream: an error response
// whose JSON body carries code 25006 becomes the 403 refusal. Anything else, a body it cannot read in
// full included, goes on exactly as it came.
func RewriteResponse(resp *http.Response) error {
	if isRead(resp.Request) || !isJSONError(resp) {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+1))
	restored := io.MultiReader(bytes.NewReader(raw), resp.Body)
	resp.Body = readCloser{Reader: restored, Closer: resp.Body}
	if err != nil || len(raw) > maxErrorBody || !bodyIsReadOnly(raw) {
		return err
	}
	return replaceWithRefusal(resp)
}

// isRead reports whether the request was a GET or HEAD. PostgREST runs those in a read-only
// transaction of its own, so a 25006 there (a function that writes, called with GET) is the
// caller's mistake on any project, not the plan limit.
func isRead(req *http.Request) bool {
	return req != nil && (req.Method == http.MethodGet || req.Method == http.MethodHead)
}

// isJSONError is an error status with a plain JSON body, the only response worth reading.
func isJSONError(resp *http.Response) bool {
	if resp.StatusCode < http.StatusBadRequest || resp.Header.Get("Content-Encoding") != "" {
		return false
	}
	return strings.Contains(resp.Header.Get("Content-Type"), "json")
}

// bodyIsReadOnly reports whether a PostgREST error body names SQLSTATE 25006.
func bodyIsReadOnly(raw []byte) bool {
	var e struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(raw, &e) == nil && e.Code == SQLState
}

// refusalJSON is the refusal, encoded once. Strings and an int always encode.
var refusalJSON, _ = json.Marshal(Refusal())

// replaceWithRefusal swaps the response for the refusal.
func replaceWithRefusal(resp *http.Response) error {
	if err := resp.Body.Close(); err != nil {
		return err
	}
	resp.Body = io.NopCloser(bytes.NewReader(refusalJSON))
	resp.StatusCode = Status
	resp.Status = strconv.Itoa(Status) + " " + http.StatusText(Status)
	resp.ContentLength = int64(len(refusalJSON))
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Set("Content-Length", strconv.Itoa(len(refusalJSON)))
	return nil
}

// readCloser reads from one source and closes another.
type readCloser struct {
	io.Reader
	io.Closer
}
