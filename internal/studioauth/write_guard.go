package studioauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/supatype/server/internal/studiobootstrap"
)

// What a request acting as Studio may not write.
//
// Studio mode skips the app's row rules (acting_mode.go), so nothing in the database stops an
// editor from writing the columns that say whose a row is and when it was made. They are
// protected here, once, on the proxy every Studio and MCP write passes through:
//
//   - On create, an owner column takes the caller's own id whatever was sent, and a key or
//     timestamp the database fills is dropped so the database fills it. A key the caller types
//     (a slug, with no database default) passes.
//   - On update, a real change to an owner column, the key or a server-managed column is
//     refused with a 400 that names it. A value equal to the stored one passes, so a save that
//     sends back the whole record it loaded still works.
//
// Elevated mode is the service role and self mode is the caller under the app's own rules, so
// neither is touched.
//
// A project pushed with an engine that enforces these columns in the database (a trigger on each
// model table, entered only by a request carrying the Studio write claim) says so in its schema
// snapshot. For such a project this proxy check stands down entirely, upserts and GraphQL
// mutations included, because the database sees every write path and this proxy does not. The
// check stays only as the fallback for a project not yet pushed with that engine.
//
// TODO(post-launch): delete this fallback one release after the engine change ships:
// write_guard_update.go, write_guard_drafts.go, write_guard_increment.go and the RPC list below. See
// plans/Post-Launch-Followups.md, item 32.

// writeGuardBodyLimit bounds the write body read to rewrite or check it.
const writeGuardBodyLimit = 8 << 20

type writeKind int

const (
	writeNone writeKind = iota
	writeInsert
	writeUpdate
	writeUpsert
	writeRPCCreate
	writeRPCDraft
	writeRPCIncrement
	writeNested
)

// protectionLookup answers each table's protected columns, false when it cannot say.
type protectionLookup func(ctx context.Context) (map[string]studiobootstrap.TableProtection, bool)

// protectionLookup is the config's lookup, else the one that reads the pushed schema. Nil when
// there is neither a lookup nor a database, in which case there is no schema to protect by.
func (c Config) protectionLookup() protectionLookup {
	if c.WriteProtection != nil {
		return c.WriteProtection
	}
	if c.Resources == nil || !c.Resources.HasDatabase() {
		return nil
	}
	return func(ctx context.Context) (map[string]studiobootstrap.TableProtection, bool) {
		return studiobootstrap.WriteProtection(ctx, c.Resources)
	}
}

// databaseGuardsWrites reports whether the database enforces the protected columns itself, so
// the proxy's checks stand down. A marker that cannot be read counts as absent: the proxy check
// then runs, and refuses what it cannot check, as it did before the marker existed.
func (c Config) databaseGuardsWrites(ctx context.Context) bool {
	lookup := c.DatabaseGuard
	if lookup == nil {
		if c.Resources == nil || !c.Resources.HasDatabase() {
			return false
		}
		lookup = func(ctx context.Context) (bool, bool) {
			return studiobootstrap.DatabaseGuardsStudioWrites(ctx, c.Resources)
		}
	}
	guarded, ok := lookup(ctx)
	return ok && guarded
}

// classifyWrite says which protected write a request is, and for a table path, its table. The
// drafts functions name their table in the body, so theirs is empty here.
func classifyWrite(req *http.Request, path string) (writeKind, string) {
	method := req.Method
	if table, ok := nestedTable(path); ok && method == http.MethodPost {
		return writeNested, table
	}
	rest, ok := strings.CutPrefix(strings.TrimRight(path, "/"), "/rest/v1/")
	if !ok {
		return writeNone, ""
	}
	segments := strings.Split(rest, "/")
	if len(segments) == 2 && segments[0] == "rpc" && method == http.MethodPost {
		return classifyRPC(segments[1]), ""
	}
	if len(segments) != 1 {
		return writeNone, ""
	}
	switch method {
	case http.MethodPost:
		if isUpsert(req) {
			return writeUpsert, rest
		}
		return writeInsert, rest
	case http.MethodPatch:
		return writeUpdate, rest
	case http.MethodPut:
		return writeUpsert, rest
	}
	return writeNone, ""
}

// isUpsert reports whether an insert asks PostgREST to resolve conflicts with existing rows,
// which would write over another record: `on_conflict`, or a `resolution` preference.
func isUpsert(req *http.Request) bool {
	if req.URL.Query().Has("on_conflict") {
		return true
	}
	prefer := strings.ToLower(strings.Join(req.Header.Values("Prefer"), ","))
	return strings.Contains(prefer, "resolution=")
}

func classifyRPC(function string) writeKind {
	switch function {
	case "create_record", "create_records":
		return writeRPCCreate
	case "create_draft", "save_drafts":
		return writeRPCDraft
	case "increment":
		return writeRPCIncrement
	}
	return writeNone
}

// writeGuard is one request's protected-column check.
type writeGuard struct {
	w      http.ResponseWriter
	req    *http.Request
	inner  http.Handler
	c      Config
	sub    string
	tables map[string]studiobootstrap.TableProtection
}

// guardStudioWrite applies the protected-column rules to a request acting as Studio. It reports
// false, having written the response, when the request is refused or cannot be checked: a
// request it could not check is never forwarded.
func guardStudioWrite(w http.ResponseWriter, req2 *http.Request, inner http.Handler, c Config, adm admission, path string) bool {
	kind, table := classifyWrite(req2, path)
	if kind == writeNone && !under(path, "/graphql/v1") {
		return true
	}
	if c.databaseGuardsWrites(req2.Context()) {
		return true
	}
	if !refuseGraphQLMutation(w, req2, path) {
		return false
	}
	lookup := c.protectionLookup()
	if kind == writeNone || lookup == nil {
		return true
	}
	tables, ok := lookup(req2.Context())
	if !ok {
		WriteErrorBody(w, http.StatusServiceUnavailable, "could not check which columns Studio may write")
		return false
	}
	g := writeGuard{w: w, req: req2, inner: inner, c: c, sub: adm.actor, tables: tables}
	if !kind.checksOwnTables() && tableUnprotected(g.tables[table]) {
		return true
	}
	return g.run(kind, table)
}

func (g writeGuard) run(kind writeKind, table string) bool {
	body, ok := g.readBody()
	if !ok {
		return false
	}
	out, ok := g.rewrite(kind, table, body)
	if !ok {
		return false
	}
	g.req.Body = io.NopCloser(bytes.NewReader(out))
	g.req.ContentLength = int64(len(out))
	g.req.Header.Set("Content-Length", strconv.Itoa(len(out)))
	return true
}

func (g writeGuard) rewrite(kind writeKind, table string, body []byte) ([]byte, bool) {
	prot := g.tables[table]
	switch kind {
	case writeInsert:
		return g.created(body, prot)
	case writeUpdate:
		return body, g.unchanged(body, table, prot, g.req.URL.Query(), g.req.Header.Get("Content-Profile"))
	case writeUpsert:
		return body, g.refuse(http.StatusBadRequest, "Studio cannot upsert into \""+table+"\": use an insert or an update")
	case writeRPCCreate:
		return g.rpcCreated(body)
	case writeRPCDraft:
		return body, g.draftUnchanged(body)
	case writeRPCIncrement:
		return body, g.incrementUnchanged(body)
	case writeNested:
		return g.nested(body, table)
	}
	return body, true
}

// readBody reads the request body, which is put back whole (or rewritten) afterwards.
func (g writeGuard) readBody() ([]byte, bool) {
	if g.req.Body == nil || g.req.Body == http.NoBody {
		return nil, true
	}
	body, err := io.ReadAll(http.MaxBytesReader(g.w, g.req.Body, writeGuardBodyLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, g.refuse(http.StatusRequestEntityTooLarge, "write body too large to check")
		}
		return nil, g.refuse(http.StatusBadRequest, "could not read the write body")
	}
	return body, true
}

func (g writeGuard) refuse(status int, message string) bool {
	WriteErrorBody(g.w, status, message)
	return false
}

// tableUnprotected reports whether nothing on the table is protected.
func tableUnprotected(p studiobootstrap.TableProtection) bool {
	return len(p.Owners) == 0 && len(p.Keys) == 0 && len(p.Managed) == 0
}

// protectedColumns are the columns an update may not change, in a stable order.
func protectedColumns(p studiobootstrap.TableProtection) []string {
	cols := slices.Concat(p.Owners, p.Managed, p.Keys)
	slices.Sort(cols)
	return slices.Compact(cols)
}

// mustMarshal encodes a value that always encodes: a string, or one just decoded from JSON.
func mustMarshal(v any) json.RawMessage {
	out, _ := json.Marshal(v)
	return out
}

// graphQLMutationRefusal is what a mutation sent in Studio mode is told.
const graphQLMutationRefusal = "GraphQL changes are not available in Studio mode: use the record screens or the REST API, " +
	"or elevated mode if your role allows it"

// refuseGraphQLMutation keeps a request acting as Studio from changing data through GraphQL, where
// the protected-column rules cannot see the values. Only requests that read pass: a mutation, a
// subscription, a batch holding either, an operationName that picks one, and any body that cannot
// be parsed are refused (graphQLRequestReads fails safe). It reports false, having written the
// response, when refused.
func refuseGraphQLMutation(w http.ResponseWriter, req2 *http.Request, path string) bool {
	if !under(path, "/graphql/v1") || req2.Method == http.MethodOptions || graphQLRequestReads(req2) {
		return true
	}
	WriteErrorBody(w, http.StatusBadRequest, graphQLMutationRefusal)
	return false
}
