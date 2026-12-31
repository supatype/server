package appmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/recordkey"
)

// errNoRecord is what a get, update or delete says when no row matched. A record the app's access
// rules hide from the caller looks the same as one that does not exist, as it does over REST.
var errNoRecord = errors.New("no record matched: it does not exist, or the app's access rules do not let you reach it")

// listSpec is <prefix>_list: records of the model, filtered with the operator allow-list of the
// Studio MCP, ordered and paged.
func listSpec(ts toolSet, c mcpserver.Caller, m Model) toolSpec {
	return toolSpec{
		title: fmt.Sprintf("List %s records", m.Model),
		name:  m.tool("list"), model: m.Model, op: OpRead, schema: listSchema(m), output: listOutputSchema(m), hints: hints(true, false, false),
		description: fmt.Sprintf("List %s records you can see, filtered, ordered and paged (limit 1 to 100). %s", m.Model, m.Description),
		run: func(ctx context.Context, a toolArgs) (any, error) {
			return runList(ctx, ts, c, m, a)
		},
	}
}

type listArgs struct {
	filter map[string]string
	order  string
	limit  *int
	offset *int
	cursor string
}

func readListArgs(a toolArgs) (listArgs, error) {
	var in listArgs
	if err := a.only("filter", "order", "limit", "offset", "cursor"); err != nil {
		return in, err
	}
	for name, dst := range map[string]any{"filter": &in.filter, "order": &in.order, "limit": &in.limit, "offset": &in.offset, "cursor": &in.cursor} {
		if err := a.decode(name, dst); err != nil {
			return in, err
		}
	}
	return in, nil
}

func runList(ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, a toolArgs) (any, error) {
	in, err := readListArgs(a)
	if err != nil {
		return nil, err
	}
	if err := checkListFields(m, in); err != nil {
		return nil, err
	}
	q, err := mcpserver.BuildListQuery(m.Model, m.FieldNames(), in.filter, in.order, in.limit, in.offset)
	if err != nil {
		return nil, err
	}
	plan, err := planList(ts, c, m, in, q)
	if err != nil {
		return nil, err
	}
	plan.apply(q)
	q.Set("select", m.Select())
	resp, err := ts.gw.rest(ctx, c, m, restCall{method: http.MethodGet, query: q, header: http.Header{"Prefer": {"count=exact"}}})
	if err != nil {
		return nil, err
	}
	return plan.answer(ts, c, resp)
}

// getSpec is <prefix>_get: one record by its key.
func getSpec(ts toolSet, c mcpserver.Caller, m Model) toolSpec {
	return toolSpec{
		title: "Get " + m.aRecord(),
		name:  m.tool("get"), model: m.Model, op: OpRead, schema: getSchema(m), output: getOutputSchema(m), hints: hints(true, false, false),
		description: fmt.Sprintf("Get one %s record by its key. %s", m.Model, m.Description),
		run: func(ctx context.Context, a toolArgs) (any, error) {
			if err := a.only(m.Key...); err != nil {
				return nil, err
			}
			row, err := oneRecord(ctx, ts, c, m, http.MethodGet, a, nil, nil)
			return map[string]any{"record": row}, err
		},
	}
}

// oneRecord runs a request on the one record the key names, and returns the row it answered with.
func oneRecord(ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, method string, a toolArgs, body []byte, h http.Header) (json.RawMessage, error) {
	key, err := keyValues(m, a)
	if err != nil {
		return nil, err
	}
	resp, err := ts.gw.rest(ctx, c, m, restCall{method: method, query: keyQuery(m, key), body: body, header: h})
	if err != nil {
		return nil, err
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(resp.Body, &rows); err != nil {
		return nil, fmt.Errorf("the gateway's answer was not a list of rows: %w", err)
	}
	switch len(rows) {
	case 0:
		return nil, errNoRecord
	case 1:
		return rows[0], nil
	}
	return nil, fmt.Errorf("expected one record and the gateway sent %d", len(rows))
}

func returnRows() http.Header { return http.Header{"Prefer": {"return=representation"}} }

// createSpec is <prefix>_create: a new record from the writable fields.
func createSpec(ts toolSet, c mcpserver.Caller, m Model) toolSpec {
	return toolSpec{
		title: "Create " + m.aRecord(),
		name:  m.tool("create"), model: m.Model, op: OpCreate, schema: createSchema(m), hints: hints(false, false, false),
		description: fmt.Sprintf("Create %s. %s", m.aRecord(), m.Description),
		run: func(ctx context.Context, a toolArgs) (any, error) {
			plain, nested, err := m.splitNested(a, OpCreate)
			if err != nil {
				return nil, err
			}
			fields := m.CreateFields()
			if err := unknownFields(m, plain, fields, false); err != nil {
				return nil, err
			}
			if nested != nil {
				return runNested(ctx, ts, c, m, OpCreate, a, plain, *nested)
			}
			body, err := writeBody(fields, plain, true)
			if err != nil {
				return nil, err
			}
			if m.Drafts {
				return createDraftRecord(ctx, ts, c, m, body)
			}
			resp, err := ts.gw.rest(ctx, c, m, restCall{
				method: http.MethodPost, query: selectOnly(m), body: body, header: returnRows(),
			})
			if err != nil {
				return nil, err
			}
			row, err := firstRow(resp.Body)
			if err != nil {
				return nil, err
			}
			return writeAnswer(m, "record", "created", row), nil
		},
	}
}

func selectOnly(m Model) url.Values { return url.Values{"select": {m.Select()}} }

// firstRow reads the row a write answered with.
func firstRow(body []byte) (json.RawMessage, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) == 0 {
		return nil, errors.New("the gateway did not send back the record it wrote")
	}
	return rows[0], nil
}

// updateSpec is <prefix>_update: changes the named fields of one record. One key per call: there
// is no bulk write.
func updateSpec(ts toolSet, c mcpserver.Caller, m Model) toolSpec {
	return toolSpec{
		title: "Update " + m.aRecord(),
		name:  m.tool("update"), model: m.Model, op: OpUpdate, schema: updateSchema(m), hints: hints(false, m.nestedCan(OpDelete), !m.nestedCan(OpCreate)),
		description: fmt.Sprintf("Change fields of one %s record by its key. Give the key and at least one field. %s", m.Model, m.Description),
		run: func(ctx context.Context, a toolArgs) (any, error) {
			plain, nested, err := m.splitNested(a, OpUpdate)
			if err != nil {
				return nil, err
			}
			fields := m.UpdateFields()
			if err := unknownFields(m, plain, fields, true); err != nil {
				return nil, err
			}
			if nested != nil {
				return runNested(ctx, ts, c, m, OpUpdate, a, plain, *nested)
			}
			body, err := writeBody(fields, plain, false)
			if err != nil {
				return nil, err
			}
			if m.Drafts {
				return saveDraftRecord(ctx, ts, c, m, a, body)
			}
			row, err := oneRecord(ctx, ts, c, m, http.MethodPatch, a, body, returnRows())
			if err != nil {
				return nil, err
			}
			return writeAnswer(m, "record", "updated", row), nil
		},
	}
}

// deleteSpec is <prefix>_delete: removes one record by its key. It asks for confirm: true unless
// the model turned the confirmation off, so an agent acting on injected text cannot delete in one
// unconsidered call.
func deleteSpec(ts toolSet, c mcpserver.Caller, m Model) toolSpec {
	return toolSpec{
		title: "Delete " + m.aRecord(),
		name:  m.tool("delete"), model: m.Model, op: OpDelete, schema: deleteSchema(m), hints: hints(false, true, false),
		description: fmt.Sprintf("Delete one %s record by its key. This cannot be undone. %s", m.Model, m.Description),
		run: func(ctx context.Context, a toolArgs) (any, error) {
			allowed := m.Key
			if m.ConfirmDelete {
				allowed = append(append([]string{}, m.Key...), confirmField)
			}
			if err := a.only(allowed...); err != nil {
				return nil, err
			}
			if m.ConfirmDelete {
				if done, err := confirmDelete(ctx, ts, c, m, a); done != nil || err != nil {
					return done, err
				}
			}
			row, err := oneRecord(ctx, ts, c, m, http.MethodDelete, a, nil, returnRows())
			if err != nil {
				return nil, err
			}
			return writeAnswer(m, "deleted", "deleted", row), nil
		},
	}
}

// confirmDelete asks for the person's yes to a delete. A non-nil answer ends the call without
// deleting: the person said no. A nil answer and nil error means go ahead.
func confirmDelete(ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, a toolArgs) (any, error) {
	key, err := keyValues(m, a)
	if err != nil {
		return nil, err
	}
	parts := make([]string, len(m.Key))
	for i, col := range m.Key {
		parts[i] = key[col]
	}
	what := m.Model + " " + strings.Join(parts, " ")
	outcome, err := ts.confirm(ctx, c, m.tool("delete"), a, "Delete "+what+"?")
	if err != nil {
		return nil, err
	}
	if outcome == confirmDeclined {
		return declined("the delete of " + what), nil
	}
	return nil, nil
}

// writeAnswer is a committed write's answer: the record under field, or when it is too large to
// return, words saying what happened to it. An error would have the agent send the write again.
func writeAnswer(m Model, field, done string, row json.RawMessage) any {
	out := map[string]any{field: row}
	if fitsOutput(out) {
		return out
	}
	return bulkNote{fmt.Sprintf("Done: the %s record%s was %s. It is not shown because it is over the %d byte cap on one answer. Do not send the call again.",
		m.Model, rowKeyWords(m, row), done, maxOutputBytes)}
}

// rowKeyWords names a row by its key, as far as the row holds it.
func rowKeyWords(m Model, row json.RawMessage) string {
	var values map[string]json.RawMessage
	if json.Unmarshal(row, &values) != nil {
		return ""
	}
	var parts []string
	for _, col := range m.Key {
		if v, ok := values[col]; ok {
			parts = append(parts, col+" "+string(v))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " with " + strings.Join(parts, ", ")
}

// fitsOutput is true when out encodes within the cap on one answer.
func fitsOutput(out any) bool {
	text, err := json.Marshal(out)
	return err == nil && len(text) <= maxOutputBytes
}

// publishParams is the body of the publish function.
type publishParams struct {
	ModelTable string `json:"model_table"`
	// Ref adds exactly one of record_id (a model keyed on one field) and record_key (several).
	recordkey.Ref
	Locales []string `json:"locales,omitempty"`
}

// publishSpec is <prefix>_publish: makes a versioned record's draft live.
func publishSpec(ts toolSet, c mcpserver.Caller, m Model) toolSpec {
	return toolSpec{
		title: "Publish " + m.aRecord(),
		name:  m.tool("publish"), model: m.Model, op: OpPublish, schema: publishSchema(m), hints: hints(false, false, false),
		description: fmt.Sprintf("Publish %s, making its latest draft live. %s", m.aRecord(), m.Description),
		run: func(ctx context.Context, a toolArgs) (any, error) {
			if err := a.only(append(append([]string{}, m.Key...), "locales")...); err != nil {
				return nil, err
			}
			key, err := keyValues(m, a)
			if err != nil {
				return nil, err
			}
			p := publishParams{ModelTable: m.Table, Ref: recordRefOf(m, key)}
			if err := a.decode("locales", &p.Locales); err != nil {
				return nil, err
			}
			return publishRecord(ctx, ts, c, m, p)
		},
	}
}

func publishRecord(ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, p publishParams) (any, error) {
	resp, err := callDraftFn(ctx, ts, c, m, publishFn, p)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"note": "Done: published " + p.Ref.Words(m.Key) + "."}
	if json.Valid(resp.Body) {
		out["result"] = json.RawMessage(resp.Body)
	}
	if !fitsOutput(out) {
		delete(out, "result")
		addNote(out, "The result is not shown: it is over the cap on one answer.")
	}
	return out, nil
}

// publishKeyCollision is why the publish tool cannot be offered for m: the tool takes the key fields
// and a locales list as flat arguments, so a composite key with a field called locales would be both.
func publishKeyCollision(m Model) error {
	if len(m.Key) > 1 && slices.Contains(m.Key, publishLocalesArg) {
		return fmt.Errorf("key field `%s` of %s shares its name with the publish tool's own argument", publishLocalesArg, m.Model)
	}
	return nil
}

// publishLocalesArg is the publish tool's own argument beside the key fields.
const publishLocalesArg = "locales"
