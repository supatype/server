package appmcp

import (
	"net/url"
	"strings"
	"testing"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// compositePage is the Page model keyed on two columns.
func compositePage(t *testing.T) Model {
	t.Helper()
	m := modelNamed(t, "Page")
	m.Key = []string{"org", "seat"}
	return m
}

// A record of a model keyed on several columns is addressed by every one of them, and a call that
// names only some is refused before anything is sent.
func TestByKeyToolsFilterOnEveryKeyColumn(t *testing.T) {
	m := compositePage(t)
	for name, spec := range map[string]func(toolSet, mcpserver.Caller, Model) toolSpec{"get": getSpec, "delete": deleteSpec} {
		t.Run(name, func(t *testing.T) {
			up, last := rows(200, `[{"org":"acme","seat":"3"}]`)
			if _, err := runTool(t, up, spec, m, `{"org":"acme","seat":"3"}`); err != nil {
				t.Fatal(err)
			}
			q, _ := url.ParseQuery(strings.SplitN(last.Path, "?", 2)[1])
			if q.Get("org") != "eq.acme" || q.Get("seat") != "eq.3" {
				t.Errorf("query %v does not filter on both key columns", q)
			}
			up, last = rows(200, `[]`)
			if _, err := runTool(t, up, spec, m, `{"org":"acme"}`); err == nil || last.Path != "" {
				t.Errorf("a partial key was sent: err %v, path %q", err, last.Path)
			}
		})
	}
	up, last := rows(200, `[{"org":"acme","seat":"3"}]`)
	if _, err := runTool(t, up, updateSpec, m, `{"org":"acme","seat":"3","title":"x"}`); err != nil {
		t.Fatal(err)
	}
	q, _ := url.ParseQuery(strings.SplitN(last.Path, "?", 2)[1])
	if last.Method != "PATCH" || q.Get("org") != "eq.acme" || q.Get("seat") != "eq.3" {
		t.Errorf("update sent %s %s", last.Method, last.Path)
	}
}

// The publish function takes one record_id, so a model keyed on several columns cannot be
// published yet. It is refused rather than sent with the first key column.
func TestPublishRefusesAModelKeyedOnSeveralColumns(t *testing.T) {
	up, last := rows(200, `{}`)
	_, err := runTool(t, up, publishSpec, compositePage(t), `{"org":"acme","seat":"3"}`)
	if err == nil || !strings.Contains(err.Error(), "drafts on a model keyed on several fields are not supported by this tool yet") {
		t.Fatalf("err = %v, want a refusal naming the composite key", err)
	}
	if last.Path != "" {
		t.Errorf("publish sent %s for a composite key", last.Path)
	}
}
