package trustedtoken

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMappedValueKeepsOnlyPlainValues(t *testing.T) {
	cases := []struct {
		name string
		in   any
		ok   bool
	}{
		{"string", "ann", true},
		{"empty string", "", false},
		{"string with a control character", "a\nb", false},
		{"true", true, true},
		{"false", false, true},
		{"integer", json.Number("7"), true},
		{"float", json.Number("1.5"), true},
		{"empty number", json.Number(""), false},
		{"not a number", json.Number("abc"), false},
		{"number past float64", json.Number("1e400"), false},
		{"very long number", json.Number(strings.Repeat("1", maxScalarBytes+1)), false},
		{"list", []any{"a"}, false},
		{"object", map[string]any{"a": "b"}, false},
		{"nothing", nil, false},
	}
	for _, tc := range cases {
		got, ok := mappedValue(tc.in)
		require.Equal(t, tc.ok, ok, tc.name)
		if ok {
			require.Equal(t, tc.in, got, tc.name)
		}
	}
}

func TestIdentityKeyAcceptsOnlyStringsAndIntegers(t *testing.T) {
	k, ok := identityKey("ann")
	require.True(t, ok)
	require.Equal(t, "ann", k)

	k, ok = identityKey(json.Number("123"))
	require.True(t, ok)
	require.Equal(t, numberTag+"123", k, "a number is tagged so it never equals the same text")

	for name, v := range map[string]any{"boolean": true, "list": []any{}, "object": map[string]any{}, "nothing": nil, "float": json.Number("1.5")} {
		_, ok := identityKey(v)
		require.False(t, ok, name)
	}
}

func TestJoinIdentityLeadsWithTheTenantWhenThereIsOne(t *testing.T) {
	require.Equal(t, "t|a|b", joinIdentity("t", []string{"a", "b"}))
	require.Equal(t, "a|b", joinIdentity("", []string{"a", "b"}))
}
