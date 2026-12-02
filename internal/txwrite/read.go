package txwrite

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Arg is one SQL tool argument. Type is one of the manifest's McpSqlInputType values; anything else
// is refused, so what reaches the SQL text is a name from this file, never from the request.
type Arg struct {
	Value json.RawMessage
	Type  string
}

// ReadCall is one SQL tool call.
type ReadCall struct {
	Identity Identity
	Function pgx.Identifier // {"supatype_mcp", name}, from the manifest only
	Args     []Arg
	MaxBytes int // max_output_bytes; 0 means DefaultMaxBytes, and no call is read past MaxOutputBytes
	MaxRows  int // hard ceiling; 0 means DefaultMaxRows
}

// ReadResult is what a SQL tool returned, up to the byte cap.
type ReadResult struct {
	Rows     []json.RawMessage // each as the function returned it
	Cut      bool              // rows were left unread or dropped
	RowsRead int               // rows fetched from the database, dropped ones included
}

const (
	// DefaultMaxBytes is used when a call names no cap, and MaxOutputBytes is the most any call may ask for
	// (the CLI's own ceiling, review L5): a manifest edited by hand cannot make the gateway buffer more.
	DefaultMaxBytes = 131072
	MaxOutputBytes  = 131072
	// DefaultMaxRows is the ceiling sqlrunner uses for Studio SQL.
	DefaultMaxRows = 10000
	// fetchBatch is how many rows one FETCH asks for, so a result is never read far past the cap.
	fetchBatch = 100
	cursorName = "supatype_mcp_c"
)

// castTypes maps a manifest type to the cast written in the statement. Only these strings are ever
// placed in SQL text.
var castTypes = map[string]string{
	"text": "text", "uuid": "uuid", "integer": "integer", "bigint": "bigint", "numeric": "numeric",
	"boolean": "boolean", "date": "date", "timestamptz": "timestamptz", "jsonb": "jsonb",
}

var uuidText = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Read runs a SQL tool: BEGIN READ ONLY, Begin's settings with method GET, then
// DECLARE c NO SCROLL CURSOR FOR SELECT <fn>($1::<t1>, ...) LIMIT n and FETCH 100 at a time until
// MaxBytes is passed, then CLOSE c and COMMIT. Rows never leave the database past the batch that
// crossed the cap, because a pgx Rows.Close drains the rest of a result from the wire.
func (e *Executor) Read(ctx context.Context, call ReadCall) (ReadResult, error) {
	if err := e.Available(); err != nil {
		return ReadResult{}, err
	}
	sql, args, err := readStatement(call)
	if err != nil {
		return ReadResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, e.cfg.Budget.Total)
	defer cancel()

	res, err := e.readCursor(ctx, call, sql, args)
	if err != nil {
		return ReadResult{}, mapError(err, "", "", mapRead)
	}
	return res, nil
}

func (e *Executor) readCursor(ctx context.Context, call ReadCall, sql string, args []any) (ReadResult, error) {
	tx, err := e.Begin(ctx, call.Identity, BeginOptions{ReadOnly: true, Method: "GET", Path: "/rpc/" + call.Function[len(call.Function)-1]})
	if err != nil {
		return ReadResult{}, err
	}
	defer tx.Close()

	// Exec mode: no named statement, so a cached plan cannot go stale when a push changes what the
	// function reads (T29), and none is left behind on a pooler in transaction mode (T20).
	if _, err := tx.Pgx().Exec(ctx, sql, append([]any{pgx.QueryExecModeExec}, args...)...); err != nil {
		return ReadResult{}, err
	}
	res, err := drain(ctx, tx, call)
	if err != nil {
		return ReadResult{}, err
	}
	if _, err := tx.Pgx().Exec(ctx, "CLOSE "+cursorName); err != nil {
		return ReadResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ReadResult{}, err
	}
	return res, nil
}

// drain fetches batches until the cap is passed or the cursor is empty. The cursor holds one row more
// than MaxRows, so reaching MaxRows exactly is told apart from being cut by it.
func drain(ctx context.Context, tx *Tx, call ReadCall) (ReadResult, error) {
	maxBytes, maxRows := ClampOutput(call.MaxBytes), call.MaxRows
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}
	var res ReadResult
	used, widest := 0, 0
	for {
		batch, err := fetch(ctx, tx, batchRows(maxBytes-used, widest))
		if err != nil {
			return ReadResult{}, err
		}
		if len(batch) == 0 {
			return res, nil
		}
		res.RowsRead += len(batch)
		for _, row := range batch {
			if res.Cut || used+len(row) > maxBytes || len(res.Rows) >= maxRows {
				res.Cut = true
				continue
			}
			used += len(row)
			widest = max(widest, len(row))
			res.Rows = append(res.Rows, row)
		}
		if res.Cut {
			return res, nil
		}
	}
}

// ClampOutput is the byte cap a call is read to: its own, when it names one in 1..MaxOutputBytes, and
// otherwise the default or the ceiling.
func ClampOutput(n int) int {
	if n <= 0 {
		return DefaultMaxBytes
	}
	return min(n, MaxOutputBytes)
}

// batchRows is how many rows the next FETCH asks for: one while no row has been seen, then as many of the
// widest row seen so far as the remaining budget holds, so a small cap or a wide row means a small batch
// and what is held in memory stays near the cap, not near fetchBatch times a row (review L5). A row is read
// whole before its size is known, so one row wider than all before it can still pass the cap by its own size.
func batchRows(remaining, widest int) int {
	if widest <= 0 {
		return 1
	}
	return max(1, min(fetchBatch, remaining/widest))
}

// fetch reads one batch of n rows. Simple protocol, so the result description is never cached against a
// cursor whose shape changes from call to call.
func fetch(ctx context.Context, tx *Tx, n int) ([]json.RawMessage, error) {
	rows, err := tx.Pgx().Query(ctx, "FETCH FORWARD "+strconv.Itoa(n)+" FROM "+cursorName, pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		raw := rows.RawValues()
		if len(raw) != 1 {
			return nil, fmt.Errorf("txwrite: a SQL tool must return one jsonb column, got %d", len(raw))
		}
		out = append(out, json.RawMessage(append([]byte(nil), raw[0]...)))
	}
	return out, rows.Err()
}

// readStatement builds the DECLARE and its arguments. The function name is quoted from the manifest's
// identifier; every cast is from castTypes; every value is a parameter.
func readStatement(call ReadCall) (string, []any, error) {
	if len(call.Function) != 2 || call.Function[0] == "" || call.Function[1] == "" {
		return "", nil, errInvalidInput("a SQL tool is a function in one schema")
	}
	maxRows := call.MaxRows
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}
	calls := make([]string, len(call.Args))
	args := make([]any, 0, len(call.Args)+1)
	for i, a := range call.Args {
		cast, ok := castTypes[a.Type]
		if !ok {
			return "", nil, errInvalidInput(fmt.Sprintf("argument %d has an unknown type", i+1))
		}
		v, err := argValue(a)
		if err != nil {
			return "", nil, errInvalidInput(fmt.Sprintf("argument %d: %s", i+1, err))
		}
		calls[i] = fmt.Sprintf("$%d::%s", i+1, cast)
		args = append(args, v)
	}
	args = append(args, maxRows+1)
	sql := fmt.Sprintf("DECLARE %s NO SCROLL CURSOR FOR SELECT %s(%s) LIMIT $%d",
		cursorName, call.Function.Sanitize(), strings.Join(calls, ", "), len(args))
	return sql, args, nil
}

// argValue is the text a value is sent as, checked against its declared type. null is NULL.
func argValue(a Arg) (any, error) {
	raw := strings.TrimSpace(string(a.Value))
	if raw == "" || raw == "null" {
		return nil, nil
	}
	switch a.Type {
	case "jsonb":
		if !json.Valid([]byte(raw)) {
			return nil, fmt.Errorf("not valid JSON")
		}
		return raw, nil
	case "integer", "bigint":
		if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
			return nil, fmt.Errorf("not a whole number")
		}
		return raw, nil
	case "numeric":
		if raw[0] == '"' || raw[0] == '[' || raw[0] == '{' || raw == "true" || raw == "false" {
			return nil, fmt.Errorf("not a number")
		}
		return raw, nil
	case "boolean":
		if raw != "true" && raw != "false" {
			return nil, fmt.Errorf("not a boolean")
		}
		return raw, nil
	}
	var s string
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return nil, fmt.Errorf("not a string")
	}
	if a.Type == "uuid" && !uuidText.MatchString(s) {
		return nil, fmt.Errorf("not a uuid")
	}
	return s, nil
}
