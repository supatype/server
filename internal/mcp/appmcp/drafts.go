package appmcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// The functions a model that keeps drafts is written through. Its live row changes only by
// publishing: the schema engine refuses a direct UPDATE by the caller, and a plain INSERT is
// answered with a read the rules may hide. They live in the same schema as publish.
const (
	createRecordFn = "create_record"
	createDraftFn  = "create_draft"
)

// createRecordParams is the body of create_record.
type createRecordParams struct {
	ModelTable string          `json:"model_table"`
	Data       json.RawMessage `json:"data"`
}

// createDraftParams is the body of create_draft.
type createDraftParams struct {
	ModelTable string `json:"model_table"`
	// RecordID names the record of a model keyed on one field; RecordKey, one keyed on several. Exactly
	// one is sent.
	RecordID  string          `json:"record_id,omitempty"`
	RecordKey map[string]any  `json:"record_key,omitempty"`
	Data      json.RawMessage `json:"data"`
}

// draftAnswer is what a drafts write tells the agent. There is no record to show: the live row is
// unchanged or does not exist yet, and the draft is not readable through the model's rules.
type draftAnswer struct {
	RecordID  json.RawMessage `json:"record_id,omitempty"`
	RecordKey json.RawMessage `json:"record_key,omitempty"`
	Version   json.RawMessage `json:"version,omitempty"`
	Status    string          `json:"status"`
	Note      string          `json:"note"`
}

// createDraftRecord is <prefix>_create on a model that keeps drafts: the record starts as an
// unpublished draft and stays so until <prefix>_publish.
func createDraftRecord(ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, data []byte) (any, error) {
	resp, err := callDraftFn(ctx, ts, c, m, createRecordFn, createRecordParams{ModelTable: m.Table, Data: data})
	if err != nil {
		return nil, err
	}
	out, err := readDraftAnswer(resp.Body)
	if err != nil {
		return nil, err
	}
	out.Note = "Created as a draft. It is unpublished until you call " + m.tool("publish") + " with " + out.recordWords(m) + "."
	return out, nil
}

// saveDraftRecord is <prefix>_update on a model that keeps drafts: a new draft of the record. The
// live record does not change until <prefix>_publish.
func saveDraftRecord(ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, a toolArgs, data []byte) (any, error) {
	key, err := keyValues(m, a)
	if err != nil {
		return nil, err
	}
	id, recordKey := recordRefOf(m, key)
	resp, err := callDraftFn(ctx, ts, c, m, createDraftFn, createDraftParams{ModelTable: m.Table, RecordID: id, RecordKey: recordKey, Data: data})
	if err != nil {
		return nil, err
	}
	out, err := readDraftAnswer(resp.Body)
	if err != nil {
		return nil, err
	}
	out.Note = "Saved as a draft. The live record is unchanged until you call " + m.tool("publish") + withKey(m, key) + "."
	return out, nil
}

// recordRefOf is how a call names the record the key addresses: the one record_id of a model keyed on
// one field, or for a model keyed on several the record_key naming every key field. Exactly one is set.
func recordRefOf(m Model, key map[string]string) (id string, recordKey map[string]any) {
	if len(m.Key) <= 1 {
		return key[m.Key[0]], nil
	}
	recordKey = make(map[string]any, len(m.Key))
	for _, col := range m.Key {
		recordKey[col] = key[col]
	}
	return "", recordKey
}

// withKey is what a note adds to point at the record: nothing for a one-field key, which the agent
// just named, and every key value for a composite one.
func withKey(m Model, key map[string]string) string {
	if len(m.Key) <= 1 {
		return ""
	}
	return " with " + keyWords(m, key)
}

// keyWords names the record a key addresses for a note: the id alone for a one-field key, and
// every key value, column by column, for a composite one.
func keyWords(m Model, key map[string]string) string {
	if len(m.Key) <= 1 {
		return key[m.Key[0]]
	}
	parts := make([]string, len(m.Key))
	for i, col := range m.Key {
		parts[i] = col + "=" + key[col]
	}
	return strings.Join(parts, ", ")
}

// recordWords is keyWords for the key an answer names, since a create learns its key from the answer.
func (a draftAnswer) recordWords(m Model) string {
	if len(a.RecordKey) == 0 {
		return "this record_id"
	}
	var key map[string]json.RawMessage
	if json.Unmarshal(a.RecordKey, &key) != nil {
		return "this record_key"
	}
	text := make(map[string]string, len(key))
	for col, v := range key {
		text[col] = strings.Trim(string(v), `"`)
	}
	return keyWords(m, text)
}

// draftFnParams is the body of each function a drafts write or a publish calls.
type draftFnParams interface {
	createRecordParams | createDraftParams | publishParams
}

func callDraftFn[P draftFnParams](ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, fn string, params P) (mcpserver.UpstreamResponse, error) {
	// The params hold strings and raw JSON that was valid when it was read, so they always encode.
	body, _ := json.Marshal(params)
	return ts.gw.rest(ctx, c, m, restCall{
		method: http.MethodPost, fn: fn, body: body, header: http.Header{"Content-Profile": {publishProfile}},
	})
}

// readDraftAnswer reads the function's answer: the record id, and for a saved draft its version.
func readDraftAnswer(body []byte) (draftAnswer, error) {
	var got struct {
		RecordID  json.RawMessage `json:"record_id"`
		RecordKey json.RawMessage `json:"record_key"`
		Version   json.RawMessage `json:"version"`
	}
	if err := json.Unmarshal(body, &got); err != nil || len(got.RecordID)+len(got.RecordKey) == 0 {
		return draftAnswer{}, errors.New("the gateway saved the draft but did not say its record_id or record_key")
	}
	return draftAnswer{RecordID: got.RecordID, RecordKey: got.RecordKey, Version: got.Version, Status: "draft"}, nil
}
