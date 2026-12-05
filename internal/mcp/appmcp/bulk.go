package appmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// bulkMaxRecords is the most records one _bulk call takes (spec 5, BULK_MAX_RECORDS in the shared tool
// derivation).
const bulkMaxRecords = 50

// opBulk is what the audit line calls a _bulk call.
const opBulk = "bulk"

// bulkEnabled reports whether the model has a _bulk tool: it names an upsert key, both writes are on, and
// it has no drafts or versions (a bulk write there is refused by the gateway).
func (m Model) bulkEnabled() bool {
	return m.UpsertKey != "" && m.Has(OpCreate) && m.Has(OpUpdate) && !m.Versions
}

// bulkSpec is <prefix>_bulk: creates or updates 1 to 50 records matched by the model's upsert key, in one
// transaction. Calling it again with the same records leaves the same state, which is what idempotent says.
func bulkSpec(ts toolSet, c mcpserver.Caller, m Model) toolSpec {
	return toolSpec{
		title: fmt.Sprintf("Create or update %s records in bulk", m.Model),
		name:  m.tool("bulk"), model: m.Model, op: opBulk, schema: bulkSchema(m), output: bulkOutputSchema(m), hints: hints(false, false, true),
		description: fmt.Sprintf("Create or update 1 to %d %s records in one transaction, matched by %s. All succeed or none do. %s",
			bulkMaxRecords, m.Model, m.UpsertKey, m.Description),
		run: func(ctx context.Context, a toolArgs) (any, error) {
			return runBulk(ctx, ts, c, m, a)
		},
	}
}

// upsertKeyProps is the model's upsert key as a field: the declared one, else a string, so a call can
// still name it.
func upsertKeyProps(m Model) schema {
	if f, ok := m.Field(m.UpsertKey); ok {
		return fieldSchema(f)
	}
	return schema{"type": "string"}
}

// bulkRecordSchema is one record of a bulk call: the writable fields, with the upsert key required.
func bulkRecordSchema(m Model) schema {
	props, _ := writeProps(m.CreateFields())
	if _, ok := props[m.UpsertKey]; !ok {
		props[m.UpsertKey] = upsertKeyProps(m)
	}
	return objectSchema(props, []string{m.UpsertKey})
}

func bulkSchema(m Model) schema {
	return objectSchema(schema{
		"records": schema{
			"type": "array", "minItems": 1, "maxItems": bulkMaxRecords, "items": bulkRecordSchema(m),
			"description": "the records to create or update, each with its " + m.UpsertKey,
		},
	}, []string{"records"})
}

func bulkOutputSchema(m Model) schema {
	result := schema{
		"type": "object", "required": []string{"key", "outcome", "record"}, "additionalProperties": false,
		"properties": schema{
			"key":     upsertKeyProps(m),
			"outcome": schema{"type": "string", "enum": []string{"created", "updated"}},
			"record":  rowSchema(m),
		},
	}
	return schema{
		"type": "object", "required": []string{"results"},
		"properties": schema{"results": schema{"type": "array", "items": result}},
	}
}

// bulkResult is one record's outcome as the gateway answers it.
type bulkResult struct {
	Key     json.RawMessage `json:"key"`
	Outcome string          `json:"outcome"`
	Record  json.RawMessage `json:"record"`
}

// bulkAnswer is a _bulk call's answer. It is also what the audit line learns the outcomes from.
type bulkAnswer struct {
	Results []bulkResult `json:"results"`
}

func (b bulkAnswer) auditNote() (int, []string) {
	outcomes := make([]string, len(b.Results))
	for i, r := range b.Results {
		outcomes[i] = r.Outcome
	}
	return len(outcomes), outcomes
}

// bulkFailed is what a failed _bulk call returns beside its error, so the audit line still says how many
// records it was asked to write.
type bulkFailed struct{ records int }

func (b bulkFailed) auditNote() (int, []string) { return b.records, nil }

// runBulk checks the records against the model, sends them in one call and returns what became of each.
func runBulk(ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, a toolArgs) (any, error) {
	if err := a.only("records"); err != nil {
		return nil, err
	}
	records, err := readBulkRecords(m, a)
	if err != nil {
		return bulkFailed{len(records)}, err
	}
	resp, err := ts.gw.bulk(ctx, c, m, bulkRequestBody(records))
	if err != nil {
		return bulkFailed{len(records)}, err
	}
	var ans bulkAnswer
	if err := json.Unmarshal(resp.Body, &ans); err != nil || len(ans.Results) != len(records) {
		return bulkFailed{len(records)}, errors.New("the gateway's answer did not say what became of each record")
	}
	return fitBulk(m, ans), nil
}

// bulkRequestBody is {"records":[...]} around records the call has already checked are valid JSON, so it is
// built by joining them rather than by a marshal that could not fail.
func bulkRequestBody(records []json.RawMessage) []byte {
	return []byte(`{"records":[` + string(bytes.Join(bulkRecordBytes(records), []byte(","))) + `]}`)
}

func bulkRecordBytes(records []json.RawMessage) [][]byte {
	out := make([][]byte, len(records))
	for i, r := range records {
		out[i] = r
	}
	return out
}

// readBulkRecords reads and checks the records argument: 1 to 50 objects, each naming only writable fields
// with values inside their enums, and each carrying the upsert key. It returns the records it read even
// when one is refused, for the audit line's count.
func readBulkRecords(m Model, a toolArgs) ([]json.RawMessage, error) {
	var records []json.RawMessage
	if err := a.decode("records", &records); err != nil {
		return nil, err
	}
	if len(records) == 0 || len(records) > bulkMaxRecords {
		return records, fmt.Errorf("records must hold 1 to %d records, got %d", bulkMaxRecords, len(records))
	}
	for i, raw := range records {
		if err := checkBulkRecord(m, raw); err != nil {
			return records, fmt.Errorf("records[%d]: %w", i, err)
		}
	}
	return records, nil
}

func checkBulkRecord(m Model, raw json.RawMessage) error {
	rec, err := parseArgs(raw)
	if err != nil || len(rec) == 0 {
		return errors.New("each record must be an object")
	}
	fields := m.CreateFields()
	if err := unknownFields(m, rec, fields, false); err != nil {
		return err
	}
	for _, f := range fields {
		if v, ok := rec[f.Name]; ok {
			if err := checkEnum(f, v); err != nil {
				return err
			}
		}
	}
	if _, ok := rec[m.UpsertKey]; !ok {
		return fmt.Errorf("%s is required: it says which record this is", m.UpsertKey)
	}
	return nil
}

// bulkNote replaces an answer that does not fit the cap. The records are written, so it must not be an
// error: it says what happened and where to read the records.
type bulkNote struct{ note string }

func (n bulkNote) text() string { return n.note }

// fitBulk keeps the answer when it fits maxOutputBytes, and otherwise says what became of the records in
// words, since an error here would tell the agent a committed write had failed.
func fitBulk(m Model, ans bulkAnswer) any {
	if text, err := json.Marshal(ans); err == nil && len(text) <= maxOutputBytes {
		return ans
	}
	created := 0
	for _, r := range ans.Results {
		if r.Outcome == "created" {
			created++
		}
	}
	return bulkAudited{bulkNote{fmt.Sprintf(
		"Done: %d records written (%d created, %d updated). The records are not shown because the answer is over the %d byte cap: read them with %s_get or %s_list.",
		len(ans.Results), created, len(ans.Results)-created, maxOutputBytes, m.Prefix(), m.Prefix())}, ans}
}

// bulkAudited is a note that still carries the outcomes for the audit line.
type bulkAudited struct {
	bulkNote
	ans bulkAnswer
}

func (b bulkAudited) auditNote() (int, []string) { return b.ans.auditNote() }

// bulk sends a _bulk call to the gateway's bulk route for the model's table, as the caller.
func (g gatewayClient) bulk(ctx context.Context, c mcpserver.Caller, m Model, body []byte) (mcpserver.UpstreamResponse, error) {
	return g.send(ctx, c, http.MethodPost, bulkPrefix+url.PathEscape(m.Table), body, http.Header{})
}
