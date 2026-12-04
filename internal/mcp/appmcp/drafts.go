package appmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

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
	ModelTable string          `json:"model_table"`
	RecordID   string          `json:"record_id"`
	Data       json.RawMessage `json:"data"`
}

// draftAnswer is what a drafts write tells the agent. There is no record to show: the live row is
// unchanged or does not exist yet, and the draft is not readable through the model's rules.
type draftAnswer struct {
	RecordID json.RawMessage `json:"record_id"`
	Version  json.RawMessage `json:"version,omitempty"`
	Status   string          `json:"status"`
	Note     string          `json:"note"`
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
	out.Note = "Created as a draft. It is unpublished until you call " + m.tool("publish") + " with this record_id."
	return out, nil
}

// saveDraftRecord is <prefix>_update on a model that keeps drafts: a new draft of the record. The
// live record does not change until <prefix>_publish.
func saveDraftRecord(ctx context.Context, ts toolSet, c mcpserver.Caller, m Model, a toolArgs, data []byte) (any, error) {
	key, err := keyValues(m, a)
	if err != nil {
		return nil, err
	}
	if len(m.Key) != 1 {
		return nil, fmt.Errorf("model %s has a key of %d columns, and a draft is saved by a single record id", m.Model, len(m.Key))
	}
	id := key[m.Key[0]]
	resp, err := callDraftFn(ctx, ts, c, m, createDraftFn, createDraftParams{ModelTable: m.Table, RecordID: id, Data: data})
	if err != nil {
		return nil, err
	}
	out, err := readDraftAnswer(resp.Body)
	if err != nil {
		return nil, err
	}
	out.Note = "Saved as a draft. The live record is unchanged until you call " + m.tool("publish") + "."
	return out, nil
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
		RecordID json.RawMessage `json:"record_id"`
		Version  json.RawMessage `json:"version"`
	}
	if err := json.Unmarshal(body, &got); err != nil || len(got.RecordID) == 0 {
		return draftAnswer{}, errors.New("the gateway saved the draft but did not say its record_id")
	}
	return draftAnswer{RecordID: got.RecordID, Version: got.Version, Status: "draft"}, nil
}
