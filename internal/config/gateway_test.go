package config

import "testing"

// TestLoadReadsTheAbsorbedVariables covers the fields that used to be read with
// os.Getenv from inside twelve packages. The point is not that envconfig works;
// it is that each variable is still spelled exactly as the deployment spells it,
// because the surface must not move in this phase.
func TestLoadReadsTheAbsorbedVariables(t *testing.T) {
	env := map[string]string{
		"SUPATYPE_CLOUD_ACTIVITY_ENABLED":  "true",
		"SUPATYPE_CLOUD_ACTIVITY_URL":      "http://cp:4001",
		"SUPATYPE_CONTROL_PLANE_URL":       "http://cp:8080",
		"SUPATYPE_CONTROL_PLANE_SECRET":    "cp-s3cret",
		"SUPATYPE_INTERNAL_HMAC_SECRET":    "s3cret",
		"SUPATYPE_NONPROD":                 "true",
		"SUPATYPE_BLOCK_BOT_UA":            "true",
		"MAU_EMAIL_SALT":                   "pepper",
		"VALKEY_ADDR":                      "valkey:6379",
		"SUPATYPE_SQL_DATABASE_URL":        "postgres://a/b",
		"SUPATYPE_SQL_EDITOR_DATABASE_URL": "postgres://e/f",
		"SUPATYPE_CHANGELOG_DATABASE_URL":  "postgres://r/s",
		"DATABASE_URL":                     "postgres://c/d",
		"SUPATYPE_DB_SCHEMA":               "app",
		"SUPATYPE_SQLRUNNER_INSECURE":      "yes",
		"POSTGRES_PASSWORD":                "pw",
		"STUDIO_ADMIN_ROLES":               "admin,owner",
		"LOG_LEVEL":                        "debug",
	}
	for k, v := range env {
		t.Setenv(k, v)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}

	for name, got := range map[string]string{
		"SUPATYPE_CLOUD_ACTIVITY_URL":      cfg.CloudActivityURL,
		"SUPATYPE_CONTROL_PLANE_URL":       cfg.ControlPlaneURL,
		"SUPATYPE_CONTROL_PLANE_SECRET":    cfg.ControlPlaneSecret,
		"SUPATYPE_INTERNAL_HMAC_SECRET":    cfg.InternalHMACSecret,
		"MAU_EMAIL_SALT":                   cfg.MAUEmailSalt,
		"VALKEY_ADDR":                      cfg.ValkeyAddrLegacy,
		"SUPATYPE_SQL_DATABASE_URL":        cfg.SQLDatabaseURL,
		"SUPATYPE_SQL_EDITOR_DATABASE_URL": cfg.SQLEditorDatabaseURL,
		"SUPATYPE_CHANGELOG_DATABASE_URL":  cfg.ChangeLogDatabaseURL,
		"DATABASE_URL":                     cfg.DatabaseURL,
		"SUPATYPE_DB_SCHEMA":               cfg.SQLSchema,
		"POSTGRES_PASSWORD":                cfg.PostgresPassword,
		"STUDIO_ADMIN_ROLES":               cfg.StudioAdminRoles,
		"LOG_LEVEL":                        cfg.LogLevel,
	} {
		if got != env[name] {
			t.Errorf("%s: got %q, want %q", name, got, env[name])
		}
	}

	// The custom bool types must actually be reached by envconfig; a plain bool
	// would have rejected "yes" and "on" outright.
	for name, got := range map[string]bool{
		"SUPATYPE_CLOUD_ACTIVITY_ENABLED": cfg.CloudActivityEnabled.Bool(),
		"SUPATYPE_NONPROD":                cfg.NonProd.Bool(),
		"SUPATYPE_BLOCK_BOT_UA":           cfg.BlockBotUA.Bool(),
		"SUPATYPE_SQLRUNNER_INSECURE":     cfg.SQLRunnerInsecure.Bool(),
	} {
		if !got {
			t.Errorf("%s: want true, got false", name)
		}
	}
}

// The strict switches must keep refusing "1", which is the behaviour a plain
// bool field would have silently widened.
func TestStrictSwitchesStillRefuseOne(t *testing.T) {
	t.Setenv("SUPATYPE_CLOUD_ACTIVITY_ENABLED", "1")
	t.Setenv("SUPATYPE_SQLRUNNER_INSECURE", "1")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CloudActivityEnabled.Bool() {
		t.Error(`SUPATYPE_CLOUD_ACTIVITY_ENABLED="1" must not enable cloud metering`)
	}
	if !cfg.SQLRunnerInsecure.Bool() {
		t.Error(`SUPATYPE_SQLRUNNER_INSECURE="1" must be accepted, as it always has been`)
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][2]string{
		"SUPATYPE_CLOUD_ACTIVITY_URL": {cfg.CloudActivityURL, "http://control-plane:4001"},
		"SUPATYPE_CONTROL_PLANE_URL":  {cfg.ControlPlaneURL, "http://control-plane:8080"},
		"SUPATYPE_MODE":               {cfg.Mode, "dev"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s default: got %q, want %q", name, got[0], got[1])
		}
	}
}

// TestTagDefaultsMatchConstants stops the two spellings of a default drifting.
// The tag is what Load applies; the constant is what a consumer falls back to
// when handed a Config that never went through Load. If they disagree, the
// behaviour depends on how the Config was built, which is exactly the class of
// bug the route-table lock caught when the default was only in the tag.
func TestTagDefaultsMatchConstants(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]string{
		"ControlPlaneURL":  {cfg.ControlPlaneURL, DefaultControlPlaneURL},
		"CloudActivityURL": {cfg.CloudActivityURL, DefaultCloudActivityURL},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s: tag default %q does not match the exported constant %q", name, pair[0], pair[1])
		}
	}
}

func TestSQLDSNPrefersTheSupatypeVariable(t *testing.T) {
	both := &Config{SQLDatabaseURL: "postgres://admin/db", DatabaseURL: "postgres://app/db"}
	if got := both.SQLDSN(); got != "postgres://admin/db" {
		t.Errorf("SUPATYPE_SQL_DATABASE_URL should win, got %q", got)
	}

	fallback := &Config{DatabaseURL: "postgres://app/db"}
	if got := fallback.SQLDSN(); got != "postgres://app/db" {
		t.Errorf("should fall back to DATABASE_URL, got %q", got)
	}

	whitespace := &Config{SQLDatabaseURL: "   ", DatabaseURL: "postgres://app/db"}
	if got := whitespace.SQLDSN(); got != "postgres://app/db" {
		t.Errorf("a blank Supatype DSN should not shadow the fallback, got %q", got)
	}

	if got := (&Config{}).SQLDSN(); got != "" {
		t.Errorf("no DSN configured should be empty, got %q", got)
	}
}

// The change-log listener's DSN wins when set, so a deployment whose SQL DSN may not use
// replication slots can give the listener a login that may; unset, it keeps the SQL DSN.
func TestChangeLogDSNFallsBackToTheSQLDSN(t *testing.T) {
	both := &Config{ChangeLogDatabaseURL: " postgres://repl/db ", SQLDatabaseURL: "postgres://admin/db"}
	if got := both.ChangeLogDSN(); got != "postgres://repl/db" {
		t.Errorf("SUPATYPE_CHANGELOG_DATABASE_URL should win, trimmed, got %q", got)
	}

	fallback := &Config{ChangeLogDatabaseURL: "  ", SQLDatabaseURL: "postgres://admin/db"}
	if got := fallback.ChangeLogDSN(); got != "postgres://admin/db" {
		t.Errorf("should fall back to SQLDSN, got %q", got)
	}

	if got := (&Config{DatabaseURL: "postgres://app/db"}).ChangeLogDSN(); got != "postgres://app/db" {
		t.Errorf("should fall back through SQLDSN to DATABASE_URL, got %q", got)
	}
}

// The editor DSN wins when set, and a deployment that never set it keeps running
// the editor on the SQL DSN it already had.
func TestSQLEditorDSNFallsBackToTheSQLDSN(t *testing.T) {
	both := &Config{SQLEditorDatabaseURL: " postgres://editor/db ", SQLDatabaseURL: "postgres://admin/db"}
	if got := both.SQLEditorDSN(); got != "postgres://editor/db" {
		t.Errorf("SUPATYPE_SQL_EDITOR_DATABASE_URL should win, trimmed, got %q", got)
	}

	fallback := &Config{SQLEditorDatabaseURL: "  ", SQLDatabaseURL: "postgres://admin/db"}
	if got := fallback.SQLEditorDSN(); got != "postgres://admin/db" {
		t.Errorf("should fall back to SQLDSN, got %q", got)
	}

	if got := (&Config{DatabaseURL: "postgres://app/db"}).SQLEditorDSN(); got != "postgres://app/db" {
		t.Errorf("should fall all the way back to DATABASE_URL, got %q", got)
	}
}

// A value the decoder cannot parse must stop the process at startup rather than
// leaving the field at its zero value, which for a bool would silently mean
// "off" for something the deployment asked to turn on.
func TestLoadRejectsAnUnparseableValue(t *testing.T) {
	t.Setenv("SUPATYPE_APP_SPA_FALLBACK", "notabool")

	if _, err := Load(); err == nil {
		t.Fatal("want an error for a bool field set to a non-boolean")
	}
}

// The two custom bool types never fail to decode: anything unrecognised is
// false. That is deliberate, and it means a typo in one of these switches
// disables the feature rather than refusing to boot.
func TestLoadAcceptsAnyValueForTheCustomBools(t *testing.T) {
	t.Setenv("SUPATYPE_CLOUD_ACTIVITY_ENABLED", "notabool")
	t.Setenv("SUPATYPE_SQLRUNNER_INSECURE", "notabool")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("custom bools should not fail to decode: %v", err)
	}
	if cfg.CloudActivityEnabled.Bool() || cfg.SQLRunnerInsecure.Bool() {
		t.Error("an unrecognised value must leave the switch off")
	}
}

// Four names, one address. The point of the test is the precedence rather than
// the plumbing: an operator part-way through the rename has two of these set,
// and which one wins decides whether their cache is reached at all.
func TestKeyspaceAddressPrefersTheCurrentSpelling(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"nothing set", nil, ""},
		{"current name", map[string]string{"SUPATYPE_KEYSPACE_ADDR": "db:6379"}, "db:6379"},
		{"unprefixed current name", map[string]string{"KEYSPACE_ADDR": "db:6379"}, "db:6379"},
		{"valkey-era name", map[string]string{"SUPATYPE_VALKEY_ADDR": "valkey:6379"}, "valkey:6379"},
		{"unprefixed valkey-era name", map[string]string{"VALKEY_ADDR": "valkey:6379"}, "valkey:6379"},
		{
			"both eras set",
			map[string]string{"SUPATYPE_KEYSPACE_ADDR": "db:6379", "SUPATYPE_VALKEY_ADDR": "valkey:6379"},
			"db:6379",
		},
		{
			"both spellings of the current name",
			map[string]string{"SUPATYPE_KEYSPACE_ADDR": "db:6379", "KEYSPACE_ADDR": "bare:6379"},
			"db:6379",
		},
		{
			"unprefixed current name beats the prefixed old one",
			map[string]string{"KEYSPACE_ADDR": "db:6379", "SUPATYPE_VALKEY_ADDR": "valkey:6379"},
			"db:6379",
		},
		{"whitespace is not an address", map[string]string{"SUPATYPE_KEYSPACE_ADDR": "   "}, ""},
		{
			"whitespace does not mask the next name",
			map[string]string{"SUPATYPE_KEYSPACE_ADDR": " ", "SUPATYPE_VALKEY_ADDR": "valkey:6379"},
			"valkey:6379",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.KeyspaceAddress(); got != tc.want {
				t.Errorf("KeyspaceAddress() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The project keyspace address falls back to the platform one rather than to "",
// which is what keeps a single-keyspace deployment working unchanged: set one
// address and both halves resolve to it. Falling back to "" would switch every
// existing deployment's response cache off on upgrade, silently.
func TestProjectKeyspaceAddressFallsBackToTheKeyspaceAddress(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"nothing set", nil, ""},
		{
			"only one keyspace configured",
			map[string]string{"SUPATYPE_KEYSPACE_ADDR": "db:6379"},
			"db:6379",
		},
		{
			"split",
			map[string]string{
				"SUPATYPE_KEYSPACE_ADDR":         "postgres-platform:6379",
				"SUPATYPE_PROJECT_KEYSPACE_ADDR": "postgres:6379",
			},
			"postgres:6379",
		},
		{
			"unprefixed spelling",
			map[string]string{
				"SUPATYPE_KEYSPACE_ADDR": "postgres-platform:6379",
				"PROJECT_KEYSPACE_ADDR":  "postgres:6379",
			},
			"postgres:6379",
		},
		{
			"prefixed beats unprefixed",
			map[string]string{
				"SUPATYPE_PROJECT_KEYSPACE_ADDR": "postgres:6379",
				"PROJECT_KEYSPACE_ADDR":          "bare:6379",
			},
			"postgres:6379",
		},
		{
			"whitespace does not mask the fallback",
			map[string]string{
				"SUPATYPE_KEYSPACE_ADDR":         "db:6379",
				"SUPATYPE_PROJECT_KEYSPACE_ADDR": "   ",
			},
			"db:6379",
		},
		{
			"the fallback follows the valkey-era spellings too",
			map[string]string{"VALKEY_ADDR": "valkey:6379"},
			"valkey:6379",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.ProjectKeyspaceAddress(); got != tc.want {
				t.Errorf("ProjectKeyspaceAddress() = %q, want %q", got, tc.want)
			}
		})
	}
}

// SUPATYPE_PUBLIC_ENV is on unless a deployment turns it off, and a blank line
// in a .env means unset, so on.
func TestPublicEnvSwitch(t *testing.T) {
	for value, want := range map[string]bool{"": true, "  ": true, "true": true, "false": false, "off": false} {
		t.Setenv("SUPATYPE_PUBLIC_ENV", value)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if cfg.PublicEnv.On() != want {
			t.Errorf("SUPATYPE_PUBLIC_ENV=%q: On() = %v, want %v", value, cfg.PublicEnv.On(), want)
		}
	}
	if !(&Config{}).PublicEnv.On() {
		t.Error("a Config built without Load must serve the public env")
	}
}

func TestVerifiesTenantHeader(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  *Config
		want bool
	}{
		"nil":                         {nil, false},
		"self-host standalone":        {&Config{Mode: "standalone"}, false},
		"dev":                         {&Config{Mode: "dev", TenantMasterSecret: "m"}, false},
		"managed with no key":         {&Config{Mode: "managed"}, false},
		"managed with blank key":      {&Config{Mode: "managed", TenantSigningKey: "  "}, false},
		"managed per-project":         {&Config{Mode: "managed", TenantSigningKey: "k", ManagedProjectRef: "p"}, true},
		"managed platform server":     {&Config{Mode: "managed", TenantMasterSecret: "m"}, true},
		"managed legacy shared":       {&Config{Mode: "managed", TenantHMACSecret: "s"}, true},
		"standalone with a key unset": {&Config{Mode: "standalone", TenantSigningKey: "k"}, false},
	} {
		if got := tc.cfg.VerifiesTenantHeader(); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
