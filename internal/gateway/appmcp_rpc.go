package gateway

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/supatype/server/internal/proxy"
)

// The app MCP may call three rpcs in the supatype schema, and no others: publish a saved draft
// (Phase-15.6 decision A14), and the two functions a drafts model is written through, because the
// engine refuses a direct write to its live row. Each is a write by the caller that runs as the caller,
// so the schema's own rules still decide who may do what; this check only decides that the model offers
// it. Their hooks and validators run in the data API's hook middleware (internal/modelhooks), which is
// why it is safe to open them at all: without that, a call would skip them.

const (
	// publishRESTPath is the publish rpc path.
	publishRESTPath  = "/rest/v1/rpc/publish"
	createRecordPath = "/rest/v1/rpc/create_record"
	createDraftPath  = "/rest/v1/rpc/create_draft"
	// publishProfile is the schema the functions live in.
	publishProfile = "supatype"
)

// argKind is what one argument of an rpc must be.
type argKind int

const (
	argText      argKind = iota // a non-empty string, required
	argObject                   // a JSON object, required
	argOptInt                   // an integer or null, may be left out
	argOptList                  // a list of strings or null, may be left out
	argRecordID                 // record_id: a non-empty string, may be left out (the model's key shape decides)
	argRecordKey                // record_key: a JSON object, may be left out (the model's key shape decides)
)

// appRPC is what the gateway knows of one admitted function: the operation the manifest names for it,
// the arguments it takes, and what the model must keep. Anything else in a call is refused, so the call
// judged is the call that runs.
type appRPC struct {
	op   string
	args map[string]argKind
	keep func(proxy.AppMCPModel) bool
	// record is set when the function names a record, by record_id or record_key: exactly the one the
	// model's key requires.
	record bool
}

var appRPCs = map[string]appRPC{
	publishRESTPath: {
		op:     "publish",
		args:   map[string]argKind{"model_table": argText, "record_id": argRecordID, "record_key": argRecordKey, "version": argOptInt, "locales": argOptList},
		keep:   func(m proxy.AppMCPModel) bool { return m.Versions },
		record: true,
	},
	createRecordPath: {
		op:   "create",
		args: map[string]argKind{"model_table": argText, "data": argObject},
		keep: func(m proxy.AppMCPModel) bool { return m.Drafts },
	},
	createDraftPath: {
		op:     "update",
		args:   map[string]argKind{"model_table": argText, "record_id": argRecordID, "record_key": argRecordKey, "data": argObject},
		keep:   func(m proxy.AppMCPModel) bool { return m.Drafts },
		record: true,
	},
}

// appRPCFor is the admitted function r names. A path that only decodes to one is not it: the same rule
// as restTable, since a parser that read an escape differently would be a way around.
func appRPCFor(r *http.Request) (appRPC, bool) {
	fn, ok := appRPCs[r.URL.Path]
	return fn, ok && !strings.ContainsAny(r.URL.EscapedPath(), `%\`)
}

// readSupatypeFnCall is the front half of every rpc check: a POST with the supatype profile, no query,
// no plan or Prefer the gateway cannot judge, and a body within bounds.
func readSupatypeFnCall(r *http.Request) ([]byte, *appRefusal) {
	if r.Method != http.MethodPost {
		return nil, notExposed(http.StatusForbidden, "")
	}
	if strings.TrimSpace(r.Header.Get("Content-Profile")) != publishProfile {
		return nil, notExposed(http.StatusBadRequest, "")
	}
	if r.URL.RawQuery != "" {
		return nil, invalidQuery()
	}
	if _, ref := checkPlanAndPrefer(r); ref != nil {
		return nil, ref
	}
	return readAppBody(r)
}

// checkAppRPC judges a call to fn: a well-formed body for it, for an exposed model that keeps what fn
// needs and offers its operation, the write scope, and (for a data argument) only writable fields.
func checkAppRPC(r *http.Request, fn appRPC, app *proxy.AppMCP, schema string, scopes []string) (*dataCall, *appRefusal) {
	raw, ref := readSupatypeFnCall(r)
	if ref != nil {
		return nil, ref
	}
	table, data, args, ok := decodeRPCArgs(raw, fn)
	if !ok {
		return nil, invalidBody()
	}
	model, ok := app.ModelForTable(schema, table)
	if !ok || !fn.keep(model) || !app.Allows(model, fn.op) {
		return nil, notExposed(http.StatusForbidden, "")
	}
	// The generic refusal, naming nothing: which key a model has is not for a caller to learn by guessing.
	if fn.record && !model.NamesRecordBy(args) {
		return nil, invalidBody()
	}
	if ref := requireWrite(scopes); ref != nil {
		return nil, ref
	}
	if data != nil {
		if ref := refuseUnwritable(model, data); ref != nil {
			return nil, ref
		}
	}
	return &dataCall{body: raw}, nil
}

// decodeRPCArgs is the model_table, the data object (nil when fn takes none) and every argument of a
// well-formed body for fn, and false for anything else: not an object, a key fn does not take, or an
// argument that is missing, empty or of the wrong kind. Whether record_id or record_key is the right
// way to name the record is the model's to say, so that is judged once the model is known.
func decodeRPCArgs(raw []byte, fn appRPC) (table string, data, args map[string]json.RawMessage, ok bool) {
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return "", nil, nil, false
	}
	for key := range args {
		if _, known := fn.args[key]; !known {
			return "", nil, nil, false
		}
	}
	for name, kind := range fn.args {
		if !argWellFormed(args, name, kind, &table, &data) {
			return "", nil, nil, false
		}
	}
	return table, data, args, true
}

// argWellFormed checks args[name] against kind. The model_table and data arguments are also decoded
// into table and data.
func argWellFormed(args map[string]json.RawMessage, name string, kind argKind, table *string, data *map[string]json.RawMessage) bool {
	v, present := args[name]
	switch kind {
	case argText:
		var s string
		if json.Unmarshal(v, &s) != nil || s == "" {
			return false
		}
		if name == "model_table" {
			*table = s
		}
		return true
	case argObject:
		return json.Unmarshal(v, data) == nil && *data != nil
	case argRecordID:
		var s string
		return !present || json.Unmarshal(v, &s) == nil && s != ""
	case argRecordKey:
		var key map[string]json.RawMessage
		return !present || json.Unmarshal(v, &key) == nil && key != nil
	case argOptInt:
		var n *int
		return !present || json.Unmarshal(v, &n) == nil
	default:
		var l []string
		return !present || json.Unmarshal(v, &l) == nil
	}
}
