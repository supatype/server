package appmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

func TestArgumentsThatCannotBeEncodedAreRefused(t *testing.T) {
	if _, err := (toolArgs{"a": json.RawMessage("{")}).encode(); err == nil {
		t.Fatal("invalid JSON in the arguments encoded")
	}
}

func TestACustomToolWhoseArgumentsCannotBeEncodedIsRefusedBeforeTheGateway(t *testing.T) {
	spec := customSpec(toolSet{}, mcpserver.Caller{}, Tool{Name: "t"})
	if _, err := spec.run(context.Background(), toolArgs{"a": json.RawMessage("{")}); err == nil {
		t.Fatal("a tool ran with arguments that cannot be encoded")
	}
}

func TestACustomToolWithNoCapOrInputUsesTheDefaults(t *testing.T) {
	var tool Tool
	if tool.maxOutput() != maxOutputBytes {
		t.Errorf("maxOutput = %d, want %d", tool.maxOutput(), maxOutputBytes)
	}
	if got := tool.inputSchema(); got["type"] != "object" {
		t.Errorf("inputSchema = %v, want an object schema", got)
	}
}

func TestAnUpsertKeyThatIsNotAWritableFieldIsStillOfferedInTheRecordSchema(t *testing.T) {
	m := Model{Model: "Task", UpsertKey: "ref", Fields: []Field{{Name: "ref", Type: "text"}, {Name: "title", Type: "text", Writable: true}}}
	props, _ := bulkRecordSchema(m)["properties"].(schema)
	if _, ok := props["ref"].(schema); !ok {
		t.Fatalf("the upsert key is missing from %v", props)
	}
	if got := upsertKeyProps(Model{UpsertKey: "undeclared"}); got["type"] != "string" {
		t.Errorf("an undeclared upsert key = %v, want a string", got)
	}
}

func TestBulkRecordsThatAreNotAListAreRefused(t *testing.T) {
	if _, err := readBulkRecords(Model{}, toolArgs{"records": json.RawMessage("3")}); err == nil {
		t.Fatal("a records value that is not a list was read")
	}
}

func TestTheBulkRequestBodyIsTheRecordsInAList(t *testing.T) {
	got := string(bulkRequestBody([]json.RawMessage{json.RawMessage(`{"a":1}`), json.RawMessage(`{"b":2}`)}))
	if got != `{"records":[{"a":1},{"b":2}]}` {
		t.Errorf("body = %s", got)
	}
}

func TestAConflictNamesTheConstraintThatRefusedIt(t *testing.T) {
	err := refusal(mcpserver.UpstreamResponse{Status: http.StatusConflict, Body: []byte(`{"error":"conflict","constraint":"tasks_ref_key"}`)}, "tok")
	if !strings.Contains(err.Msg, `(constraint "tasks_ref_key")`) {
		t.Errorf("message = %q", err.Msg)
	}
}

// A person who says no to a custom tool's question gets an answer that says so, and the tool is not called.
func TestSayingNoToACustomToolsQuestionDoesNotCallIt(t *testing.T) {
	r := toolsRig(t, nil)
	r.gw.manifest = strings.Replace(r.gw.manifest, `"confirm": false,
      "max_output_bytes": 131072
    },
    {
      "name": "entity_impact"`, `"confirm": true,
      "max_output_bytes": 131072
    },
    {
      "name": "entity_impact"`, 1)
	cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: newProtocol, handler: (&asked{}).handler(no)})
	res := call(t, cs, "summarise_week", args{"since": "x"})
	if res.IsError || !strings.Contains(textOf(res), "The person said no") {
		t.Fatalf("result error=%v %q", res.IsError, textOf(res))
	}
	if n := len(r.gw.seen("/app-mcp/tools/")); n != 0 {
		t.Fatalf("a declined call reached the gateway %d times", n)
	}
}
