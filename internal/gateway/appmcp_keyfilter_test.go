package gateway

import (
	"testing"

	"github.com/supatype/server/internal/proxy"
)

func TestAWriteMustPinEveryKeyColumn(t *testing.T) {
	composite := proxy.AppMCPModel{Model: "Line", Key: []string{"order_id", "line_no"}}
	cases := []struct {
		name  string
		query string
		model proxy.AppMCPModel
		ok    bool
	}{
		{"both key columns", "order_id=eq.1&line_no=eq.2", composite, true},
		{"one of two", "order_id=eq.1", composite, false},
		{"a range on the second", "order_id=eq.1&line_no=lt.5", composite, false},
		{"extra filters beside the key", "order_id=eq.1&line_no=eq.2&note=eq.x", composite, true},
		{"no key declared", "id=eq.1", proxy.AppMCPModel{Model: "Loose"}, false},
	}
	for _, c := range cases {
		if got := requireKeyFilters(c.query, c.model) == nil; got != c.ok {
			t.Errorf("%s: admitted = %v, want %v", c.name, got, c.ok)
		}
	}
}
