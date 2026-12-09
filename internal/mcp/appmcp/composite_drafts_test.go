package appmcp

import (
	"encoding/json"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// compositeDraftsManifest has Seat, a model that keeps drafts and is keyed on org and seat, and
// Locale, whose key field is named like the publish tool's own locales argument.
const compositeDraftsManifest = `{
  "name": "Acme Seats",
  "instructions": "",
  "models": [
    {"model": "Seat", "schema": "public", "table": "seat", "description": "A seat",
     "tool_prefix": "seat", "operations": ["read", "create", "update", "publish"], "key": ["org", "seat"], "confirm_delete": true, "versions": true, "drafts": true,
     "fields": [
       {"name": "org", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": null},
       {"name": "seat", "type": "integer", "readable": true, "writable": true, "required": true, "enum": null, "description": null},
       {"name": "title", "type": "text", "readable": true, "writable": true, "required": false, "enum": null, "description": null}
     ]},
    {"model": "Locale", "schema": "public", "table": "locale", "description": "A locale",
     "tool_prefix": "locale", "operations": ["read", "update", "publish"], "key": ["org", "locales"], "confirm_delete": true, "versions": true, "drafts": true,
     "fields": [
       {"name": "org", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": null},
       {"name": "locales", "type": "text", "readable": true, "writable": true, "required": true, "enum": null, "description": null}
     ]}
  ]}`

func compositeRig(t *testing.T, restBody string) (*rig, func(name string, a args) *sdk.CallToolResult) {
	t.Helper()
	r := newRig(t, nil)
	r.gw.manifest = compositeDraftsManifest
	r.gw.restBody = restBody
	cs := r.connect(t, token(t, "u1", nil))
	return r, func(name string, a args) *sdk.CallToolResult { return call(t, cs, name, a) }
}

func bodyOf(t *testing.T, r *rig) map[string]json.RawMessage {
	t.Helper()
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(lastRest(t, r).Body), &out); err != nil {
		t.Fatalf("body %s: %v", lastRest(t, r).Body, err)
	}
	return out
}

func TestUpdateOnACompositeDraftsModelSendsRecordKey(t *testing.T) {
	r, do := compositeRig(t, `{"record_key":{"org":"acme","seat":3},"version":2,"status":"draft"}`)

	out := structured(t, do("seat_update", args{"org": "acme", "seat": 3, "title": "v2"}))

	req := lastRest(t, r)
	if !strings.HasPrefix(req.URI, "/rest/v1/rpc/create_draft") {
		t.Fatalf("request = %s %s", req.Method, req.URI)
	}
	body := bodyOf(t, r)
	if _, has := body["record_id"]; has {
		t.Errorf("a composite draft was sent a record_id: %s", req.Body)
	}
	if string(body["record_key"]) != `{"org":"acme","seat":"3"}` {
		t.Errorf("record_key = %s, want every key field", body["record_key"])
	}
	if string(out["record_key"]) != `{"org":"acme","seat":3}` {
		t.Errorf("answer record_key = %s", out["record_key"])
	}
	if _, has := out["record_id"]; has {
		t.Errorf("answer carried a record_id: %v", out)
	}
	if note := string(out["note"]); !strings.Contains(note, "org=acme") || !strings.Contains(note, "seat=3") {
		t.Errorf("note = %s, want it to name every key value", note)
	}
}

func TestCreateOnACompositeDraftsModelReadsTheRecordKeyBack(t *testing.T) {
	_, do := compositeRig(t, `{"record_key":{"org":"acme","seat":3},"version":1,"status":"draft"}`)

	out := structured(t, do("seat_create", args{"org": "acme", "seat": 3, "title": "x"}))

	if string(out["record_key"]) != `{"org":"acme","seat":3}` {
		t.Errorf("record_key = %s", out["record_key"])
	}
	if note := string(out["note"]); !strings.Contains(note, "seat_publish") || !strings.Contains(note, "org=acme") || !strings.Contains(note, "seat=3") {
		t.Errorf("note = %s, want the publish tool and every key value", note)
	}
}

func TestPublishOnACompositeModelSendsRecordKey(t *testing.T) {
	r, do := compositeRig(t, `null`)

	out := structured(t, do("seat_publish", args{"org": "acme", "seat": 3, "locales": []string{"en"}}))

	req := lastRest(t, r)
	if !strings.HasPrefix(req.URI, "/rest/v1/rpc/publish") {
		t.Fatalf("request = %s %s", req.Method, req.URI)
	}
	if req.Body != `{"model_table":"seat","record_key":{"org":"acme","seat":"3"},"locales":["en"]}` {
		t.Errorf("body = %s", req.Body)
	}
	if note := string(out["note"]); !strings.Contains(note, "org=acme") || !strings.Contains(note, "seat=3") {
		t.Errorf("note = %s, want every key value", note)
	}
}

func TestACompositeDraftWithoutAKeyPartIsNeverSent(t *testing.T) {
	r, do := compositeRig(t, `null`)
	for _, name := range []string{"seat_update", "seat_publish"} {
		a := args{"org": "acme", "title": "x"}
		if res := do(name, a); !res.IsError {
			t.Errorf("%s with a partial key was accepted", name)
		}
	}
	if n := len(r.gw.seen("/rest/v1/")); n != 0 {
		t.Errorf("a partial key reached the data API %d times", n)
	}
}

func TestADraftAnswerWithNoRecordIsRefused(t *testing.T) {
	_, do := compositeRig(t, `{"version":1}`)
	res := do("seat_update", args{"org": "acme", "seat": 3, "title": "x"})
	if !res.IsError || !strings.Contains(textOf(res), "did not say its record_id or record_key") {
		t.Errorf("got %v %q", res.IsError, textOf(res))
	}
}

// A key field named locales would be the same argument as the publish tool's own locales list, so the
// model's publish tool is not offered rather than read one way and sent another.
func TestAKeyFieldNamedLikeThePublishToolsOwnArgumentIsRefused(t *testing.T) {
	r := newRig(t, nil)
	r.gw.manifest = compositeDraftsManifest
	cs := r.connect(t, token(t, "u1", nil))

	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	if names["locale_publish"] || !names["seat_publish"] || !names["locale_update"] {
		t.Errorf("tools = %v, want seat_publish and locale_update but no locale_publish", names)
	}

	want := "key field `locales` of Locale shares its name with the publish tool's own argument"
	if err := publishKeyCollision(modelNamed2(t, "Locale")); err == nil || err.Error() != want {
		t.Errorf("collision = %v, want %q", err, want)
	}
	if err := publishKeyCollision(modelNamed2(t, "Seat")); err != nil {
		t.Errorf("a model with no collision was refused: %v", err)
	}
}

func modelNamed2(t *testing.T, name string) Model {
	t.Helper()
	var mf Manifest
	if err := json.Unmarshal([]byte(compositeDraftsManifest), &mf); err != nil {
		t.Fatal(err)
	}
	for _, m := range mf.Models {
		if m.Model == name {
			return m
		}
	}
	t.Fatalf("no model %s", name)
	return Model{}
}

func TestACreateAnswerThatIsNotAKeyObjectStillPointsAtPublish(t *testing.T) {
	_, do := compositeRig(t, `{"record_key":[1],"version":1}`)
	out := structured(t, do("seat_create", args{"org": "acme", "seat": 3}))
	if note := string(out["note"]); !strings.Contains(note, "seat_publish with this record_key") {
		t.Errorf("note = %s", note)
	}
}

func TestACreateAnswerWithOnlyARecordIDKeepsTheOldWording(t *testing.T) {
	_, do := compositeRig(t, `{"record_id":"x","version":1}`)
	out := structured(t, do("seat_create", args{"org": "acme", "seat": 3}))
	if note := string(out["note"]); !strings.Contains(note, "seat_publish with this record_id.") {
		t.Errorf("note = %s", note)
	}
}

func TestCallingThePublishToolOfACollidingModelIsRefusedBeforeAnythingIsSent(t *testing.T) {
	up, last := rows(200, `{}`)
	_, err := runTool(t, up, publishSpec, modelNamed2(t, "Locale"), `{"org":"acme","locales":"en"}`)
	if err == nil || !strings.Contains(err.Error(), "shares its name with the publish tool's own argument") || last.Path != "" {
		t.Errorf("err = %v, sent %q", err, last.Path)
	}
}
