package appmcp

import (
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// A write whose record is too large to return is still a success: it is committed, and an error
// would have the agent send it again. The answer names the record.
func TestAWriteWithARecordOverTheCapSaysItWasSaved(t *testing.T) {
	big := `"` + strings.Repeat("a", maxOutputBytes) + `"`
	for name, c := range map[string]struct {
		tool  string
		args  args
		saved string
	}{
		"create": {"task_create", args{"title": "t"}, "created"},
		"update": {"task_update", args{"id": "abc", "title": "t"}, "updated"},
		"delete": {"task_delete", args{"id": "abc", "confirm": true}, "deleted"},
	} {
		r := newRig(t, nil)
		r.gw.restBody = `[{"id":"abc","title":` + big + `}]`
		res := call(t, r.connect(t, token(t, "u1", nil)), c.tool, c.args)
		got := textOf(res)
		for _, part := range []string{c.saved, `id "abc"`, "Do not send the call again"} {
			if res.IsError || !strings.Contains(got, part) {
				t.Errorf("%s: error %v, %.300q does not say %q", name, res.IsError, got, part)
			}
		}
		if entry := r.audit.all()[0]; entry.Result != mcpserver.ResultOK {
			t.Errorf("%s audited as %s", name, entry.Result)
		}
	}
}

// Publishing is committed too, so a large answer from the function is left out of the reply.
func TestAPublishWithAResultOverTheCapStillSucceeds(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restStatus, r.gw.restBody = http.StatusOK, `{"snapshot":"`+strings.Repeat("a", maxOutputBytes)+`"}`
	res := call(t, r.connect(t, token(t, "u1", nil)), "page_publish", args{"id": "abc"})
	if got := textOf(res); res.IsError || !strings.Contains(got, "published") || len(got) > 1000 {
		t.Errorf("error %v: %.300q", res.IsError, got)
	}
}

// A row is named by the key columns it holds, and not at all when it holds none or is no object.
func TestARowWithoutItsKeyIsNotNamed(t *testing.T) {
	m := Model{Key: []string{"tenant", "id"}}
	for row, want := range map[string]string{`{"tenant":3,"id":"a"}`: ` with tenant 3, id "a"`, `{"other":1}`: "", `[1]`: ""} {
		if got := rowKeyWords(m, []byte(row)); got != want {
			t.Errorf("%s is named %q, want %q", row, got, want)
		}
	}
}
