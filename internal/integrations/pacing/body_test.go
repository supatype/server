package pacing

import (
	"encoding/json"
	"io"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
)

func TestARequestBodyIsSentAsItIs(t *testing.T) {
	r, err := requestBody(spec.RequestSpec{Body: []byte(`{"q":1}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	if string(got) != `{"q":1}` {
		t.Fatalf("want the body unchanged, got %s", got)
	}
	if r, _ := requestBody(spec.RequestSpec{}, nil); r != nil {
		t.Fatalf("no body means no reader, got %v", r)
	}
}

// graphqlBody sends a GraphQL request and returns the variables the outside service would read.
func graphqlBody(t *testing.T, variables map[string]json.RawMessage, vars map[string]string) map[string]any {
	t.Helper()
	r, err := requestBody(spec.RequestSpec{GraphQL: "query ($id: ID!) { node(id: $id) { id } }", Variables: variables}, vars)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Variables map[string]any `json:"variables"`
	}
	raw, _ := io.ReadAll(r)
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatalf("the body is not JSON: %s", raw)
	}
	return sent.Variables
}

// A refetch names its record in a variable, as the path names it: the call's id goes into the
// placeholder rather than the placeholder going to the outside service.
func TestGraphQLVariablesGetTheCallsValues(t *testing.T) {
	got := graphqlBody(t, map[string]json.RawMessage{"id": json.RawMessage(`"gid://example/Item/{id}"`)}, map[string]string{"id": "16328161853770"})
	if got["id"] != "gid://example/Item/16328161853770" {
		t.Fatalf("id = %v, want the placeholder filled", got["id"])
	}
}

// Nested values are filled too, a name the call has no value for is left as written, and a value
// that needs escaping stays valid JSON.
func TestGraphQLVariablesFillNestedAndLeaveUnknownNames(t *testing.T) {
	vars := map[string]string{"id": `a"b`, "tenant": "tenant.example.com"}
	got := graphqlBody(t, map[string]json.RawMessage{
		"filter": json.RawMessage(`{"ids": ["{id}"], "query": "domain:{tenant} {unknown}", "first": 10}`),
	}, vars)
	filter, _ := got["filter"].(map[string]any)
	ids, _ := filter["ids"].([]any)
	if len(ids) != 1 || ids[0] != `a"b` {
		t.Fatalf("ids = %v, want the quoted id", filter["ids"])
	}
	if filter["query"] != "domain:tenant.example.com {unknown}" {
		t.Fatalf("query = %v", filter["query"])
	}
	if filter["first"] != float64(10) {
		t.Fatalf("first = %v, want the number kept", filter["first"])
	}
}

func TestGraphQLVariablesThatAreNotJSONAreRefused(t *testing.T) {
	if _, err := requestBody(spec.RequestSpec{GraphQL: "{ x }", Variables: map[string]json.RawMessage{"x": json.RawMessage(`{`)}}, nil); err == nil {
		t.Fatal("variables that are not JSON were sent")
	}
}
