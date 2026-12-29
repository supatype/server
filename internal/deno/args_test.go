package deno

import (
	"slices"
	"testing"
)

func TestRunArgs(t *testing.T) {
	plain := New("deno", "router.ts", 8001, nil, false)
	want := []string{"run", "--allow-net", "--allow-env", "--allow-read", "router.ts"}
	if got := plain.args(); !slices.Equal(got, want) {
		t.Errorf("args = %v, want %v", got, want)
	}

	denying := New("deno", "router.ts", 8001, nil, true)
	denying.DenyRead("/p/.env,/p/.supatype/cloud.json")
	want = []string{"run", "--watch", "--allow-net", "--allow-env", "--allow-read", "--deny-read=/p/.env,/p/.supatype/cloud.json", "router.ts"}
	if got := denying.args(); !slices.Equal(got, want) {
		t.Errorf("args = %v, want %v", got, want)
	}
}
