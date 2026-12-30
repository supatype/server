package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"
	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
	"github.com/supatype/server/internal/txwrite"
	"github.com/supatype/server/internal/utilities"
)

// POST /app-mcp/bulk/{table}: create or update 1 to 50 records of an exposed model in one transaction,
// matched by the model's upsert key (spec 8, design Phase3-Txwrite). The transaction path
// (internal/txwrite) runs it as the end user, so row rules, field masks and audit triggers see what
// they see for a REST write.

func buildAppMCPBulk(d *Deps) http.Handler { return d.appMCP().callerHandler(respondBulk) }

// txExecutor is the app MCP's transaction path, built once from the data pool and the same hook
// options the REST middleware has. Without the data pool every call answers 503 tx_path_unavailable.
func (d *Deps) txExecutor() *txwrite.Executor {
	d.txOnce.Do(func() {
		if d.TxWrite != nil {
			return
		}
		cfg := txwrite.Config{
			ExtraSearchPath: d.Config.DataExtraSearchPathList(),
			Managed:         d.Config.VerifiesTenantHeader(),
			ProjectRef:      d.Config.ManagedProjectRef,
		}
		if pool, err := d.Resources.DataPool(); err == nil {
			cfg.Pool = pool
		}
		d.TxWrite = txwrite.New(cfg, txwrite.WithHooks(modelhooks.NewRunner(newHookOptions(d)), newAfterRows(d)))
	})
	return d.TxWrite
}

// withBulkOnlyWhereItRuns drops the upsert key from the models the MCP is told about when this server has
// no transaction path, or the model has drafts or versions, so the MCP leaves its _bulk tool out of
// tools/list instead of offering a tool every call of which would be refused. It also drops the
// children, so the MCP leaves the children arguments out of the input schemas: a nested write runs on
// the same path, and a drafts model is refused by the route.
func withBulkOnlyWhereItRuns(models []proxy.AppMCPModel, pathOn bool) []proxy.AppMCPModel {
	out := slices.Clone(models)
	for i := range out {
		if !pathOn || out[i].Versions {
			out[i].UpsertKey = ""
		}
		if !pathOn || out[i].Drafts {
			out[i].Children = nil
		}
	}
	return out
}

// bulkBody is the request body: nothing but the records.
type bulkBody struct {
	Records []json.RawMessage `json:"records"`
}

// readyBulk is a bulk write that has passed every check.
type readyBulk struct {
	model   proxy.AppMCPModel
	records []map[string]json.RawMessage
}

func respondBulk(w http.ResponseWriter, a *appMCP, caller appCaller, r *http.Request) {
	call, ok := a.readBulk(w, caller, r)
	if !ok {
		return
	}
	if err := a.writes().Available(); err != nil {
		writeTxError(w, err, false)
		return
	}
	again := func() bool {
		if a.stillAdmitted(w, r) {
			call, ok = a.readBulk(w, caller, r)
			return ok
		}
		return false
	}
	ask := turnAsk{lane: a.line.transactions, visitor: visitor{sub: caller.sub}, wait: waitLeft(r), again: again}
	a.inTurn(w, r, ask, func(w http.ResponseWriter, r *http.Request) { a.runBulk(w, caller, r, call) })
}

// readBulk reads and judges the call. It answers the refusal itself.
func (a *appMCP) readBulk(w http.ResponseWriter, caller appCaller, r *http.Request) (readyBulk, bool) {
	app, _ := a.app(r)
	model, ref := bulkModel(app, a.restSchema(r), chi.URLParam(r, "table"), caller.scopes)
	if ref != nil {
		writeAppRefusal(w, ref)
		return readyBulk{}, false
	}
	records, ref := readBulkRecords(r, model)
	if ref != nil {
		writeAppRefusal(w, ref)
		return readyBulk{}, false
	}
	return readyBulk{model: model, records: records}, true
}

func (a *appMCP) runBulk(w http.ResponseWriter, caller appCaller, r *http.Request, call readyBulk) {
	id, err := a.bulkIdentity(r, caller)
	if err != nil {
		writeMintFailure(w, err)
		return
	}
	results, err := a.writes().Upsert(r.Context(), txwrite.UpsertCall{Identity: id, Table: bulkTable(call.model, a.restSchema(r)), Records: call.records})
	if err != nil {
		writeTxError(w, err, false)
		return
	}
	utilities.WriteJSON(w, http.StatusOK, map[string]any{"results": bulkResults(call.model, results)})
}

// bulkModel is the exposed model the call names, once it is known the call may upsert it: the model
// declares an upsert key and both create and update, neither switched off, the token may write, and the
// model has no drafts or versions (a versioned write is a draft write the transaction path does not do
// yet, design finding 7).
func bulkModel(app *proxy.AppMCP, schema, table string, scopes []string) (proxy.AppMCPModel, *appRefusal) {
	model, ok := app.ModelForTable(schema, table)
	if !ok || model.UpsertKey == "" || !app.Allows(model, "create") || !app.Allows(model, "update") {
		return model, notExposed(http.StatusForbidden, "")
	}
	if model.Versions {
		return model, notExposed(http.StatusBadRequest, "")
	}
	if ref := requireWrite(scopes); ref != nil {
		return model, ref
	}
	if f, ok := model.Field(model.UpsertKey); !ok || !f.Writable {
		return model, notExposed(http.StatusBadRequest, model.UpsertKey)
	}
	return model, nil
}

// readBulkRecords reads the body and checks it as checkAppBody checks a create: 1 to 50 objects, every
// key an exposed, writable field, and every record carrying the upsert key.
func readBulkRecords(r *http.Request, model proxy.AppMCPModel) ([]map[string]json.RawMessage, *appRefusal) {
	raw, ref := readAppBody(r)
	if ref != nil {
		return nil, ref
	}
	var body bulkBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || dec.More() {
		return nil, invalidBody()
	}
	if len(body.Records) == 0 || len(body.Records) > txwrite.UpsertMaxRecords {
		return nil, &appRefusal{status: http.StatusBadRequest, code: "invalid_body",
			message: "a bulk call takes 1 to " + strconv.Itoa(txwrite.UpsertMaxRecords) + " records"}
	}
	out := make([]map[string]json.RawMessage, len(body.Records))
	for i, rec := range body.Records {
		if err := json.Unmarshal(rec, &out[i]); err != nil || out[i] == nil {
			return nil, invalidBody()
		}
		if ref := checkBulkRecord(model, out[i]); ref != nil {
			return nil, ref
		}
	}
	return out, nil
}

func checkBulkRecord(model proxy.AppMCPModel, rec map[string]json.RawMessage) *appRefusal {
	if ref := refuseUnwritable(model, rec); ref != nil {
		return ref
	}
	if _, ok := rec[model.UpsertKey]; !ok {
		return &appRefusal{status: http.StatusBadRequest, code: "invalid_body", message: "every record needs " + model.UpsertKey}
	}
	return nil
}

// bulkTable is the model as the transaction path needs it. The columns are read from the catalog per
// call, so a push that changes the table is seen by the next one.
func bulkTable(model proxy.AppMCPModel, restSchema string) txwrite.Table {
	schema := model.Schema
	if schema == "" {
		schema = restSchema
	}
	return txwrite.Table{
		Schema: schema, Name: model.Table, Key: model.Key, UpsertKey: model.UpsertKey,
		Returning: fieldNames(model),
	}
}

// bulkIdentity is who the transaction runs as: the minted claims (the same map the token carries), and
// a request shaped as the REST path would have forwarded it, which the hooks read the caller, the tenant
// and the MCP marks from.
func (a *appMCP) bulkIdentity(r *http.Request, caller appCaller) (txwrite.Identity, error) {
	claims, err := studioauth.AppMCPUserClaims(a.wantAud, caller.claims, a.now())
	if err != nil {
		return txwrite.Identity{}, err
	}
	token, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(a.secret)) // an HMAC key is bytes: this cannot fail
	forwarded := a.forwardWith(r, token, caller, &dataCall{})
	return txwrite.Identity{
		Claims: claims, ClientID: caller.clientID, RequestID: utilities.GetRequestID(r.Context()),
		Depth: modelhooks.DepthOf(r), Schema: a.restSchema(r), Request: forwarded,
	}, nil
}

// bulkResults is the answer's results in request order. The key is the record's own value for the
// upsert key when the model returns it, so its JSON type is the field's own (a number for an integer key).
func bulkResults(model proxy.AppMCPModel, results []txwrite.UpsertResult) []map[string]any {
	out := make([]map[string]any, len(results))
	for i, res := range results {
		var key any = res.Key
		var rec map[string]json.RawMessage
		if json.Unmarshal(res.Record, &rec) == nil {
			if v, ok := rec[model.UpsertKey]; ok {
				key = v
			}
		}
		out[i] = map[string]any{"key": key, "outcome": res.Outcome, "record": json.RawMessage(res.Record)}
	}
	return out
}

// writeTxError answers a transaction path error as design 3.7 lists them. It carries the code and the
// record to blame, a constraint's name, a validator's field and a hook's own body, never SQL, a detail
// or a hint. A nested write passes withPath: every one of its errors says which row of the request it
// blames, "" when the call as a whole is at fault.
func writeTxError(w http.ResponseWriter, err error, withPath bool) {
	var e *txwrite.Error
	if !errors.As(err, &e) {
		utilities.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": txwrite.CodeInternal})
		return
	}
	if e.IsRule() {
		// A write rule of the schema (a stale save, a column fixed after create) answers with the same body
		// here as on REST, so one client parser serves both.
		utilities.WriteJSON(w, e.Status, e.RuleBody())
		return
	}
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfter))
	}
	utilities.WriteJSON(w, e.Status, txErrorBody(e, withPath))
}

// txErrorBody is the JSON of e. The path is there when it names a row, and on a nested write always.
func txErrorBody(e *txwrite.Error, withPath bool) map[string]any {
	body := map[string]any{"error": e.Code}
	if e.Key != "" {
		body["key"] = e.Key
	}
	if e.Path != "" || withPath {
		body["path"] = e.Path
	}
	if e.Max > 0 {
		body["max"] = e.Max
	}
	switch {
	case e.Code == txwrite.CodeValidation:
		// The body of a refused field validator, with the record: error and message are the validator's.
		body["error"], body["field"], body["message"] = e.Message, e.Field, e.Message
	case e.Code == txwrite.CodeRefused && len(e.Body) > 0:
		body["body"] = hookBody(e.Body)
	}
	if e.Constraint != "" {
		body["constraint"] = e.Constraint
	}
	if e.Message != "" && e.Code != txwrite.CodeValidation {
		body["message"] = e.Message
	}
	return body
}

// hookBody is a hook's refusal as the caller sent it: JSON stays JSON, anything else is text.
func hookBody(b []byte) any {
	if json.Valid(b) {
		return json.RawMessage(b)
	}
	return string(b)
}
