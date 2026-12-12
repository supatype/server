package gateway

import (
	"strings"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/modelhooks"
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

// A job's function is called where an after hook's is, under the hooks namespace, and the call is
// signed with the secret the hooks are signed with.
func TestAJobsFunctionIsCalledWhereAnAfterHooksIs(t *testing.T) {
	cfg := &config.Config{FunctionsWorkerURL: "http://worker:8001", JWTSecret: "shared"}
	inv := scheduleInvoker(cfg, func() *proxy.RouteManifest { return &proxy.RouteManifest{} }, false)
	url, err := inv.Resolve("nightly-report")
	if err != nil || url != "http://worker:8001/"+modelhooks.HooksRoutePrefix+"nightly-report" {
		t.Fatalf("function URL = %q, %v", url, err)
	}
	if inv.Secret != "shared" {
		t.Errorf("the call is signed with %q, want the JWT secret the hooks use", inv.Secret)
	}
}
