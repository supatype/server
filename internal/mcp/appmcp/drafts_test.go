package appmcp

import (
	"encoding/json"
	"strings"
	"testing"
)

// draftsManifest has one model that keeps drafts (Doc) and one that keeps history only (Memo).
// Its key is spelled in the same shape the CLI writes, so a missing "drafts" key on Memo is the
// shape of a manifest from before the key existed.
const draftsManifest = `{
  "name": "Acme Docs",
  "instructions": "",
  "models": [
    {"model": "Doc", "schema": "public", "table": "doc", "description": "A document with drafts",
     "tool_prefix": "doc", "operations": ["read", "create", "update", "publish"], "key": ["id"], "confirm_delete": true, "versions": true, "drafts": true,
     "fields": [
       {"name": "id", "type": "uuid", "readable": true, "writable": false, "required": false, "enum": null, "description": null},
       {"name": "title", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": null}
     ]},
    {"model": "Memo", "schema": "public", "table": "memo", "description": "A memo with history only",
     "tool_prefix": "memo", "operations": ["read", "create", "update"], "key": ["id"], "confirm_delete": true, "versions": true,
     "fields": [
       {"name": "id", "type": "uuid", "readable": true, "writable": false, "required": false, "enum": null, "description": null},
       {"name": "title", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": null}
     ]}
  ]}`

func TestCreateOnADraftsModelCallsCreateRecord(t *testing.T) {
	r := newRig(t, nil)
	r.gw.manifest = draftsManifest
	r.gw.restBody = `{"record_id":"d1","version":1,"status":"draft"}`
	cs := r.connect(t, token(t, "u1", nil))

	out := structured(t, call(t, cs, "doc_create", args{"title": "Plan"}))

	req := lastRest(t, r)
	if req.Method != "POST" || !strings.HasPrefix(req.URI, "/rest/v1/rpc/create_record") {
		t.Fatalf("request = %s %s, want POST /rest/v1/rpc/create_record", req.Method, req.URI)
	}
	if req.Header.Get("Content-Profile") != "supatype" {
		t.Errorf("Content-Profile = %q, want supatype", req.Header.Get("Content-Profile"))
	}
	if req.Body != `{"data":{"title":"Plan"},"model_table":"doc"}` && req.Body != `{"model_table":"doc","data":{"title":"Plan"}}` {
		t.Errorf("body = %s", req.Body)
	}
	assertDraftAnswer(t, out, "d1")
}

func TestUpdateOnADraftsModelCallsCreateDraft(t *testing.T) {
	r := newRig(t, nil)
	r.gw.manifest = draftsManifest
	r.gw.restBody = `{"record_id":"d1","version":2,"status":"draft"}`
	cs := r.connect(t, token(t, "u1", nil))

	out := structured(t, call(t, cs, "doc_update", args{"id": "d1", "title": "Plan v2"}))

	reqs := r.gw.seen("/rest/v1/")
	if len(reqs) != 1 {
		t.Fatalf("an update on a drafts model made %d data calls, want 1", len(reqs))
	}
	req := reqs[0]
	if req.Method != "POST" || !strings.HasPrefix(req.URI, "/rest/v1/rpc/create_draft") {
		t.Fatalf("request = %s %s, want POST /rest/v1/rpc/create_draft", req.Method, req.URI)
	}
	if req.Header.Get("Content-Profile") != "supatype" {
		t.Errorf("Content-Profile = %q, want supatype", req.Header.Get("Content-Profile"))
	}
	var body struct {
		ModelTable string         `json:"model_table"`
		RecordID   string         `json:"record_id"`
		Data       map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(req.Body), &body); err != nil {
		t.Fatalf("body %s: %v", req.Body, err)
	}
	if body.ModelTable != "doc" || body.RecordID != "d1" || len(body.Data) != 1 || body.Data["title"] != "Plan v2" {
		t.Errorf("body = %s", req.Body)
	}
	assertDraftAnswer(t, out, "d1")
}

func TestAHistoryOnlyModelStillWritesThroughRest(t *testing.T) {
	r := newRig(t, nil)
	r.gw.manifest = draftsManifest
	r.gw.restBody = `[{"id":"m1","title":"x"}]`
	cs := r.connect(t, token(t, "u1", nil))

	structured(t, call(t, cs, "memo_create", args{"title": "x"}))
	if req := lastRest(t, r); req.Method != "POST" || !strings.HasPrefix(req.URI, "/rest/v1/memo") {
		t.Errorf("create = %s %s, want POST /rest/v1/memo", req.Method, req.URI)
	}
	structured(t, call(t, cs, "memo_update", args{"id": "m1", "title": "y"}))
	if req := lastRest(t, r); req.Method != "PATCH" || !strings.HasPrefix(req.URI, "/rest/v1/memo?") {
		t.Errorf("update = %s %s, want PATCH /rest/v1/memo", req.Method, req.URI)
	}
}

// assertDraftAnswer checks what a drafts write answers: the key, the status, and a note that says
// nothing is live yet. It never claims a live record, because there is none to show.
func assertDraftAnswer(t *testing.T, out map[string]json.RawMessage, id string) {
	t.Helper()
	if string(out["record_id"]) != `"`+id+`"` {
		t.Errorf("record_id = %s, want %q", out["record_id"], id)
	}
	if string(out["status"]) != `"draft"` {
		t.Errorf("status = %s, want draft", out["status"])
	}
	if _, has := out["record"]; has {
		t.Errorf("a drafts write must not answer with a live record: %s", out["record"])
	}
	if !strings.Contains(string(out["note"]), "publish") {
		t.Errorf("note = %s, want a pointer to publish", out["note"])
	}
}
