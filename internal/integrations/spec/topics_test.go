package spec

import (
	"reflect"
	"testing"
)

func TestTopicsAreEveryOneTheProjectDoesSomethingWith(t *testing.T) {
	set := &Set{
		Integrations: map[string]Integration{
			"acme": {
				Events:  &Events{Handlers: map[string]string{"paid": "a", "late": "b"}},
				Erasure: map[string]ErasureRule{"erase": {}},
			},
			"other": {Events: &Events{Handlers: map[string]string{"not-acme": "c"}}},
		},
		Sources: map[string]Source{
			"orders": {Integration: "acme", Save: []string{"order", "paid"}, Remove: []string{"gone"}},
			"others": {Integration: "other", Save: []string{"not-acme"}},
		},
	}
	if got := set.Topics("acme"); !reflect.DeepEqual(got, []string{"erase", "gone", "late", "order", "paid"}) {
		t.Errorf("topics = %q", got)
	}
	if got := set.Topics("missing"); len(got) != 0 {
		t.Errorf("topics of nothing = %q", got)
	}
}
