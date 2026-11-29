package mcpserver

import (
	"net/http"
	"testing"
)

// A column whose name PostgREST reads as a control parameter cannot be filtered,
// or its filter would change the query instead of narrowing it.
func TestReservedColumnNamesCannotBeFiltered(t *testing.T) {
	m := ModelDetail{
		ModelSummary: ModelSummary{Name: "m"},
		Fields:       []FieldSummary{{Name: "order"}, {Name: "select"}, {Name: "limit"}, {Name: "title"}},
	}
	for _, col := range []string{"order", "select", "limit"} {
		if _, err := buildListQuery(m, listQuery{Filter: map[string]string{col: "eq.1"}}); err == nil {
			t.Errorf("a filter on the column %q was accepted", col)
		}
	}
	q, err := buildListQuery(m, listQuery{Filter: map[string]string{"title": "eq.x"}, Order: "order.desc"})
	if err != nil || q.Get("title") != "eq.x" || q.Get("order") != "order.desc" {
		t.Errorf("q = %v, err = %v", q, err)
	}
}

func TestParseTotal(t *testing.T) {
	cases := map[string]int64{"0-19/57": 57, "*/0": 0}
	for header, want := range cases {
		got := parseTotal(http.Header{"Content-Range": {header}})
		if got == nil || *got != want {
			t.Errorf("%q: total = %v, want %d", header, got, want)
		}
	}
	for _, header := range []string{"", "0-19/*", "garbage"} {
		if got := parseTotal(http.Header{"Content-Range": {header}}); got != nil {
			t.Errorf("%q: total = %d, want none", header, *got)
		}
	}
}
