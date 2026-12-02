package config

import (
	"reflect"
	"testing"
)

// The transaction path logs in as `authenticator` through its own variable. It never falls back to
// SQLDSN, DATABASE_URL or the editor URL: those are owner, admin or editor logins that can write past
// row rules, so a deployment that has not named the data login has the path off.
func TestDataDSNHasNoFallback(t *testing.T) {
	cfg := &Config{SQLDatabaseURL: "postgres://admin/db", DatabaseURL: "postgres://app/db", SQLEditorDatabaseURL: "postgres://ed/db"}
	if got := cfg.DataDSN(); got != "" {
		t.Fatalf("with no data URL the path must be off, got %q", got)
	}
	cfg.DataDatabaseURL = "  postgres://authenticator@db/app "
	if got := cfg.DataDSN(); got != "postgres://authenticator@db/app" {
		t.Fatalf("DataDSN = %q", got)
	}
}

func TestDataExtraSearchPathSplitsAndTrims(t *testing.T) {
	cases := map[string][]string{
		"":                       nil,
		"  ":                     nil,
		"extensions":             {"extensions"},
		" extensions , auth ,, ": {"extensions", "auth"},
	}
	for in, want := range cases {
		got := (&Config{DataExtraSearchPath: in}).DataExtraSearchPathList()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("DataExtraSearchPathList(%q) = %#v, want %#v", in, got, want)
		}
	}
}

func TestDataVariablesLoad(t *testing.T) {
	t.Setenv("SUPATYPE_DATA_DATABASE_URL", "postgres://authenticator:pw@db/app")
	t.Setenv("SUPATYPE_DATA_EXTRA_SEARCH_PATH", "extensions,auth")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DataDSN() != "postgres://authenticator:pw@db/app" || cfg.DataExtraSearchPath != "extensions,auth" {
		t.Fatalf("not read: %q %q", cfg.DataDSN(), cfg.DataExtraSearchPath)
	}
	if cfg.DataPoolMaxConns != 4 {
		t.Fatalf("the pool default is 4 (Free tiers set 2), got %d", cfg.DataPoolMaxConns)
	}
}

func TestDataPoolMaxConnsMustBePositive(t *testing.T) {
	t.Setenv("SUPATYPE_DATA_POOL_MAX_CONNS", "0")
	if _, err := Load(); err == nil {
		t.Fatal("a pool of zero connections must be refused at start")
	}
}
