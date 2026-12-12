package trustedtoken

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLookupAppliesAFilterToTheLastPart(t *testing.T) {
	claims := map[string]any{
		"dest": "https://account-1.example.test/admin",
		"user": map[string]any{"name": "ANN"},
	}
	cases := []struct {
		name string
		path []string
		want any
		ok   bool
	}{
		{"host filter", []string{"dest|host"}, "account-1.example.test", true},
		{"lower filter on a nested field", []string{"user", "name|lower"}, "ann", true},
		{"no filter is the value", []string{"user", "name"}, "ANN", true},
		{"unknown filter finds nothing", []string{"dest|reverse"}, nil, false},
		{"filter on a non-string finds nothing", []string{"user|lower"}, nil, false},
		{"missing field finds nothing", []string{"nope|host"}, nil, false},
	}
	for _, tc := range cases {
		path := append([]string(nil), tc.path...)
		got, ok := lookup(claims, path)
		require.Equal(t, tc.ok, ok, tc.name)
		if ok {
			require.Equal(t, tc.want, got, tc.name)
		}
		require.Equal(t, tc.path, path, tc.name+": the path given is not changed")
	}
}
