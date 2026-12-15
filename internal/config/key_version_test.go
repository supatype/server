package config

import (
	"strings"
	"testing"
)

func TestTenantKeyVersionIsAWholeNumberOfAtLeastOne(t *testing.T) {
	cases := []struct {
		name, value string
		want        int
		bad         bool
	}{
		{"absent", "", 1, false},
		{"one", "1", 1, false},
		{"three", "3", 3, false},
		{"padded", " 4 ", 4, false},
		{"zero", "0", 0, true},
		{"negative", "-2", 0, true},
		{"signed", "+2", 0, true},
		{"leading zero", "02", 0, true},
		{"fraction", "1.5", 0, true},
		{"word", "two", 0, true},
		{"too large", "99999999999", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SUPATYPE_TENANT_KEY_VERSION", tc.value)
			cfg, err := Load()
			if tc.bad {
				if err == nil || !strings.Contains(err.Error(), "SUPATYPE_TENANT_KEY_VERSION") {
					t.Fatalf("error %v, want one naming SUPATYPE_TENANT_KEY_VERSION", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := cfg.KeyVersion(); got != tc.want {
				t.Fatalf("KeyVersion = %d, want %d", got, tc.want)
			}
		})
	}
}
