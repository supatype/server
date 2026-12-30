package appmcp

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// Arguments over the limit are refused here, naming it, and nothing is sent to the gateway. Under
// it they are passed on, well past the 64 KiB that was the most before.
func TestToolArgumentsAreLimitedAndTheLimitIsNamed(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"1"}]`
	cs := r.connect(t, token(t, "u1", nil))
	under := call(t, cs, "task_create", args{"title": strings.Repeat("a", 400<<10)})
	if under.IsError {
		t.Fatalf("400 KiB of arguments were refused: %.200s", textOf(under))
	}
	over := call(t, cs, "task_create", args{"title": strings.Repeat("a", proxy.AppMCPMaxArgsBytes)})
	if want := strconv.Itoa(proxy.AppMCPMaxArgsBytes); !over.IsError || !strings.Contains(textOf(over), want) {
		t.Fatalf("over the limit answered %.200s, want a refusal naming %s", textOf(over), want)
	}
	if n := len(r.gw.seen("/rest/v1/")); n != 1 {
		t.Errorf("%d data calls, want only the one under the limit", n)
	}
}

// A body made from the arguments is never much larger than they were: escaping < > and & for HTML
// would make one six bytes, and a call under the limit would arrive over the gateway's.
func TestBodiesAreNotEscapedForHTML(t *testing.T) {
	task := modelNamed(t, "Task")
	const html = `"<p>a & b</p>"`
	in := toolArgs{"title": json.RawMessage(html), "id": json.RawMessage(`"<1>"`)}
	body, err := writeBody(task.UpdateFields(), in, false)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := in.encode()
	if err != nil {
		t.Fatal(err)
	}
	nested, err := nestedRequestBody(task, OpUpdate, in, nestedInput{})
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][]byte{"write": body, "custom tool": encoded, "nested": nested} {
		if !strings.Contains(string(got), html) || strings.HasSuffix(string(got), "\n") {
			t.Errorf("%s body = %q, want %s as it was sent", name, got, html)
		}
	}
}
