package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// descValues is the description of the values input, which two schema
// replacements reuse. The struct tags below spell their descriptions out, since
// a tag cannot hold a constant.
const descValues = "the fields to write, as a JSON object of field name to value"

// toolDef is everything that makes one tool: how it is described to a client,
// what it needs of the caller, and what it does.
type toolDef[In, Out any] struct {
	name        string
	title       string
	description string
	hints       *sdk.ToolAnnotations
	op          Operation
	elevated    func(In) *bool
	// in and out replace the schema inferred for json.RawMessage properties.
	in, out shapes
	run     func(ctx context.Context, c Caller, in In, mode string) (Out, error)
}

// register adds the tool to the server, behind the guard every tool runs under.
func register[In, Out any](r registrar, d toolDef[In, Out]) {
	tool := NewTool(d.name, d.title, d.description, d.hints)
	tool.InputSchema = r.inputSchema(cachedSchemaOf[In](d.name, d.in))
	tool.OutputSchema = cachedSchemaOf[Out](d.name, d.out)
	sdk.AddTool(r.s, tool, guarded(r.ts, r.resolve, d.name, d.op, d.elevated, d.run))
}

// open resolves the model a call names and the channel to the gateway.
func (ts toolSet) open(ctx context.Context, c Caller, mode, model string) (ModelDetail, gateway, error) {
	m, err := ts.resolveModel(ctx, c, model)
	if err != nil {
		return ModelDetail{}, gateway{}, err
	}
	g, err := ts.gateway(c, mode)
	return m, g, err
}

// requireDrafts refuses a model that does not keep drafts, for the tools that
// only mean something on one that does.
func requireDrafts(m ModelDetail, tool string) error {
	if !m.Drafts {
		return fmt.Errorf("model %q does not keep drafts, so %s does not apply: use create_record, update_record and delete_record, which change it directly", m.Name, tool)
	}
	return nil
}

// checkValues requires a non-empty JSON object.
func checkValues(raw json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
		return errors.New("values must be a JSON object with at least one field")
	}
	return nil
}

type listRecordsInput struct {
	modelRef
	Filter  map[string]string `json:"filter,omitempty" jsonschema:"field name to a PostgREST filter such as eq.published or gte.3 or in.(a,b). The operator is one of eq, neq, gt, gte, lt, lte, like, ilike, is, in, cs, cd. Filters are combined with AND"`
	Order   string            `json:"order,omitempty" jsonschema:"a field name with an optional .asc or .desc"`
	Limit   *int              `json:"limit,omitempty" jsonschema:"records to return, 1 to 100. Default 20"`
	Offset  *int              `json:"offset,omitempty" jsonschema:"records to skip, for paging"`
	Columns []string          `json:"columns,omitempty" jsonschema:"fields to return. Default all"`
	Draft   bool              `json:"draft,omitempty" jsonschema:"read the draft view, which shows unpublished edits. Only for a model that keeps drafts"`
	elevation
}

type listRecordsOutput struct {
	Records json.RawMessage `json:"records,omitempty"`
	Count   *int64          `json:"count,omitempty"`
}

func addListRecords(r registrar) {
	register(r, toolDef[listRecordsInput, listRecordsOutput]{
		name:        "list_records",
		title:       "List records",
		description: "List records of a model, with optional filters, ordering, columns and paging. Returns the records and, when the gateway reports it, the total count.",
		hints:       annotations(true, false),
		op:          OpRead,
		elevated:    func(in listRecordsInput) *bool { return in.Elevated },
		out:         shapes{"records": arrayShape("the records, each a JSON object")},
		run: func(ctx context.Context, c Caller, in listRecordsInput, mode string) (listRecordsOutput, error) {
			return listRecords(ctx, r.ts, c, mode, in)
		},
	})
}

func listRecords(ctx context.Context, ts toolSet, c Caller, mode string, in listRecordsInput) (listRecordsOutput, error) {
	m, g, err := ts.open(ctx, c, mode, in.Model)
	if err != nil {
		return listRecordsOutput{}, err
	}
	if in.Draft {
		if err := requireDrafts(m, "draft reads"); err != nil {
			return listRecordsOutput{}, err
		}
	}
	q, err := buildListQuery(m, listQuery{Filter: in.Filter, Order: in.Order, Limit: in.Limit, Offset: in.Offset, Columns: in.Columns})
	if err != nil {
		return listRecordsOutput{}, err
	}
	h := readHeaders(in.Draft)
	h.Set("Prefer", "count=exact")
	resp, err := g.table(ctx, http.MethodGet, m.Table, q, nil, h)
	if err != nil {
		return listRecordsOutput{}, err
	}
	if _, err := rowsOf(resp.Body); err != nil {
		return listRecordsOutput{}, err
	}
	return listRecordsOutput{Records: resp.Body, Count: parseTotal(resp.Header)}, nil
}

type getRecordInput struct {
	modelRef
	recordKey
	Draft bool `json:"draft,omitempty" jsonschema:"read the draft view, which shows unpublished edits. Only for a model that keeps drafts"`
	elevation
}

type recordOutput struct {
	Record json.RawMessage `json:"record,omitempty"`
}

func addGetRecord(r registrar) {
	register(r, toolDef[getRecordInput, recordOutput]{
		name:        "get_record",
		title:       "Get a record",
		description: "Get one record of a model by its key: id, or key for a model keyed on several fields.",
		hints:       annotations(true, false),
		op:          OpRead,
		elevated:    func(in getRecordInput) *bool { return in.Elevated },
		in:          recordKeyShapes,
		out:         shapes{"record": objectShape("the record")},
		run: func(ctx context.Context, c Caller, in getRecordInput, mode string) (recordOutput, error) {
			m, g, err := r.ts.open(ctx, c, mode, in.Model)
			if err != nil {
				return recordOutput{}, err
			}
			if in.Draft {
				if err := requireDrafts(m, "draft reads"); err != nil {
					return recordOutput{}, err
				}
			}
			return fetchOne(ctx, g, m, in.recordKey, http.MethodGet, nil, readHeaders(in.Draft))
		},
	})
}

// fetchOne runs a request on one record, selected by key, that answers with the
// rows it matched, and returns the one row or an error saying there was none.
func fetchOne(ctx context.Context, g gateway, m ModelDetail, k recordKey, method string, body []byte, h http.Header) (recordOutput, error) {
	q, err := keyQuery(m, k)
	if err != nil {
		return recordOutput{}, err
	}
	resp, err := g.table(ctx, method, m.Table, q, body, h)
	if err != nil {
		return recordOutput{}, err
	}
	row, err := oneRow(resp.Body)
	return recordOutput{Record: row}, err
}

type createRecordInput struct {
	modelRef
	Values json.RawMessage `json:"values" jsonschema:"the fields to write, as a JSON object of field name to value"`
	elevation
}

// createOutput is the answer to create_record: the row for a model that writes
// directly, or the new draft's id for one that keeps drafts.
type createOutput struct {
	Record   json.RawMessage `json:"record,omitempty"`
	RecordID json.RawMessage `json:"record_id,omitempty"`
	// RecordKey is RecordID for a model keyed on several fields: an object of every key field.
	RecordKey json.RawMessage `json:"record_key,omitempty"`
	Status    string          `json:"status,omitempty"`
	Note      string          `json:"note,omitempty"`
}

func addCreateRecord(r registrar) {
	register(r, toolDef[createRecordInput, createOutput]{
		name:        "create_record",
		title:       "Create a record",
		description: "Create a record. On a model that keeps drafts the record is created as an unpublished draft and stays unpublished until publish is called.",
		hints:       annotations(false, false),
		op:          OpWrite,
		elevated:    func(in createRecordInput) *bool { return in.Elevated },
		in:          shapes{"values": objectShape(descValues)},
		out: shapes{
			"record":     objectShape("the created record, for a model without drafts"),
			"record_id":  anyShape("the new draft's id, for a model that keeps drafts"),
			"record_key": objectShape("the new draft's key, for a model that keeps drafts and is keyed on several fields"),
		},
		run: func(ctx context.Context, c Caller, in createRecordInput, mode string) (createOutput, error) {
			return createRecord(ctx, r.ts, c, mode, in)
		},
	})
}

func createRecord(ctx context.Context, ts toolSet, c Caller, mode string, in createRecordInput) (createOutput, error) {
	m, g, err := ts.open(ctx, c, mode, in.Model)
	if err != nil {
		return createOutput{}, err
	}
	if err := checkValues(in.Values); err != nil {
		return createOutput{}, err
	}
	if m.Drafts {
		return createDraftRecord(ctx, g, m, in.Values)
	}
	resp, err := g.table(ctx, http.MethodPost, m.Table, nil, in.Values, returnRows())
	if err != nil {
		return createOutput{}, err
	}
	row, err := oneRow(resp.Body)
	return createOutput{Record: row}, err
}

type createRecordParams struct {
	ModelTable string          `json:"model_table"`
	Data       json.RawMessage `json:"data"`
}

func createDraftRecord(ctx context.Context, g gateway, m ModelDetail, values json.RawMessage) (createOutput, error) {
	resp, err := g.rpc(ctx, "create_record", createRecordParams{ModelTable: m.Table, Data: values})
	if err != nil {
		return createOutput{}, err
	}
	var answer struct {
		RecordID  json.RawMessage `json:"record_id"`
		RecordKey json.RawMessage `json:"record_key"`
	}
	if err := json.Unmarshal(resp.Body, &answer); err != nil || len(answer.RecordID)+len(answer.RecordKey) == 0 {
		return createOutput{}, errors.New("the gateway created the draft but did not say its record_id or record_key")
	}
	out := createOutput{RecordID: answer.RecordID, RecordKey: answer.RecordKey, Status: "draft"}
	out.Note = "Created as a draft. It is unpublished until you call publish with this record_id."
	if len(answer.RecordKey) > 0 {
		out.Note = "Created as a draft. It is unpublished until you call publish with this record_key."
	}
	return out, nil
}

type updateRecordInput struct {
	modelRef
	recordKey
	Values json.RawMessage `json:"values" jsonschema:"the fields to write, as a JSON object of field name to value"`
	elevation
}

func addUpdateRecord(r registrar) {
	register(r, toolDef[updateRecordInput, createOutput]{
		name:        "update_record",
		title:       "Update a record",
		description: "Update fields of a record, addressed by its key (id, or key for a model keyed on several fields). On a model that keeps drafts this saves a new draft and the live record does not change until publish is called.",
		hints:       annotations(false, true),
		op:          OpWrite,
		elevated:    func(in updateRecordInput) *bool { return in.Elevated },
		in:          recordKeyShapes.with("values", objectShape(descValues)),
		out: shapes{
			"record":     objectShape("the updated record, for a model without drafts"),
			"record_id":  anyShape("the id of the record a draft was saved for"),
			"record_key": objectShape("the key of the record a draft was saved for, for a model keyed on several fields"),
		},
		run: func(ctx context.Context, c Caller, in updateRecordInput, mode string) (createOutput, error) {
			m, g, err := r.ts.open(ctx, c, mode, in.Model)
			if err != nil {
				return createOutput{}, err
			}
			if err := checkValues(in.Values); err != nil {
				return createOutput{}, err
			}
			if m.Drafts {
				return saveDraft(ctx, g, m, in.recordKey, in.Values)
			}
			rec, err := fetchOne(ctx, g, m, in.recordKey, http.MethodPatch, in.Values, returnRows())
			return createOutput{Record: rec.Record}, err
		},
	})
}

type deleteRecordInput struct {
	modelRef
	recordKey
	elevation
}

func addDeleteRecord(r registrar) {
	register(r, toolDef[deleteRecordInput, recordOutput]{
		name:        "delete_record",
		title:       "Delete a record",
		description: "Delete a record by its key (id, or key for a model keyed on several fields). This cannot be undone. Returns the record that was deleted.",
		hints:       annotations(false, true),
		op:          OpWrite,
		elevated:    func(in deleteRecordInput) *bool { return in.Elevated },
		in:          recordKeyShapes,
		out:         shapes{"record": objectShape("the deleted record")},
		run: func(ctx context.Context, c Caller, in deleteRecordInput, mode string) (recordOutput, error) {
			m, g, err := r.ts.open(ctx, c, mode, in.Model)
			if err != nil {
				return recordOutput{}, err
			}
			return fetchOne(ctx, g, m, in.recordKey, http.MethodDelete, nil, returnRows())
		},
	})
}
