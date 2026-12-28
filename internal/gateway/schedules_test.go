package gateway

import (
	"errors"
	"strings"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

func TestTimedJobsRunOnlyForASingleProjectWithADatabase(t *testing.T) {
	manifest := func() *proxy.RouteManifest { return nil }
	withDSN := &config.Config{SQLDatabaseURL: "postgres://x/y"}

	if off := newSchedulesService(withDSN, manifest, false, true).Off(); !strings.Contains(off, "per-tenant manifests") {
		t.Errorf("one leader cannot follow every tenant's database, got off = %q", off)
	}
	if off := newSchedulesService(&config.Config{}, manifest, false, false).Off(); !strings.Contains(off, "no database DSN") {
		t.Errorf("with no database there is nowhere to elect a leader, got off = %q", off)
	}
	if off := newSchedulesService(withDSN, manifest, false, false).Off(); off != "" {
		t.Errorf("a single project with a database should keep the clock, got off = %q", off)
	}
}

func TestTimedJobsAreOffForADSNThatCannotBeRead(t *testing.T) {
	manifest := func() *proxy.RouteManifest { return nil }
	unreadable := &config.Config{SQLDatabaseURL: "postgres://user@host:notaport/db"}
	if off := newSchedulesService(unreadable, manifest, false, false).Off(); !strings.Contains(off, "cannot open the database") {
		t.Errorf("an unreadable DSN should turn the feature off with a reason, got off = %q", off)
	}
}

// A setting only the queue store's pool reads is refused there, after the leader has accepted the DSN.
func TestTimedJobsAreOffForAPoolSettingThatCannotBeRead(t *testing.T) {
	manifest := func() *proxy.RouteManifest { return nil }
	badPool := &config.Config{SQLDatabaseURL: "postgres://x/y?pool_max_conns=many"}
	if off := newSchedulesService(badPool, manifest, false, false).Off(); !strings.Contains(off, "queues: open the database") {
		t.Errorf("an unreadable pool setting should turn the feature off with a reason, got off = %q", off)
	}
}

// A job's function is called where /functions/v1/<name> forwards it, not under the hooks namespace, and
// the internal token is signed with the project's JWT secret.
func TestAJobsFunctionIsCalledWhereTheFunctionsProxyForwardsIt(t *testing.T) {
	cfg := &config.Config{FunctionsWorkerURL: "http://worker:8001", JWTSecret: "shared"}
	inv := scheduleInvoker(cfg, func() *proxy.RouteManifest { return &proxy.RouteManifest{} }, false)
	url, err := inv.Resolve("nightly-report")
	if err != nil || url != "http://worker:8001/functions/v1/nightly-report" {
		t.Fatalf("function URL = %q, %v", url, err)
	}
	if inv.Secret != "shared" {
		t.Errorf("the token is signed with %q, want the project's JWT secret", inv.Secret)
	}
}

func TestAJobsFunctionFollowsTheManifestsWorkerAndEscapesItsName(t *testing.T) {
	cfg := &config.Config{FunctionsWorkerURL: "http://static:8001"}
	m := &proxy.RouteManifest{FunctionsWorkerURL: "http://project-worker:8001/", FunctionWorkerURLs: map[string]string{"own": "http://own:9000"}}
	for fn, want := range map[string]string{
		"nightly": "http://project-worker:8001/functions/v1/nightly",
		"own":     "http://own:9000/functions/v1/own",
		"a b":     "http://project-worker:8001/functions/v1/a%20b",
	} {
		got, err := scheduleFunctionURL(cfg, m, fn, false)
		if err != nil || got != want {
			t.Errorf("%q: URL = %q, %v, want %q", fn, got, err, want)
		}
	}
}

func TestAJobsFunctionIsNotCalledWhileTheFunctionsServiceIsOff(t *testing.T) {
	off := false
	cfg := &config.Config{FunctionsWorkerURL: "http://worker:8001"}
	m := &proxy.RouteManifest{Services: map[string]proxy.ServiceSwitch{proxy.ServiceFunctions: {Enabled: &off}}}
	if _, err := scheduleFunctionURL(cfg, m, "nightly", false); !errors.Is(err, errFunctionsOff) {
		t.Errorf("err = %v, want errFunctionsOff", err)
	}
	// No worker at all means functions are not on to begin with.
	if _, err := scheduleFunctionURL(&config.Config{}, nil, "nightly", false); !errors.Is(err, errFunctionsOff) {
		t.Errorf("err = %v, want errFunctionsOff with no worker", err)
	}
}

func TestAJobsFunctionThatTheTenantDoesNotRouteIsAnError(t *testing.T) {
	on := true
	m := &proxy.RouteManifest{
		Services:           map[string]proxy.ServiceSwitch{proxy.ServiceFunctions: {Enabled: &on}},
		FunctionWorkerURLs: map[string]string{"other": "http://other:9000"},
	}
	if _, err := scheduleFunctionURL(&config.Config{}, m, "nightly", false); !errors.Is(err, errUnknownFunction) {
		t.Errorf("err = %v, want errUnknownFunction", err)
	}
}
