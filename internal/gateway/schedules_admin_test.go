package gateway

import (
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/schedules"
	"github.com/supatype/server/internal/schedules/spec"
)

// schedulesRig is the dev mux with a timed jobs service that holds one job and is off, so a run is
// refused with its reason and no function is called.
func schedulesRig(t *testing.T) *rig {
	t.Helper()
	svc := schedules.New(schedules.Deps{
		Off: "off for the test",
		Manifest: func() *proxy.RouteManifest {
			return &proxy.RouteManifest{Schedules: map[string]spec.Schedule{"poll": {Function: "poll-stock", Every: 60}}}
		},
	})
	return newRigWith(t, "dev", nil, []DepsOption{WithSchedules(svc)})
}

// The timed jobs' admin API answers under /admin/v1 to the service role only, like the functions admin
// API beside it: Studio's proxy presents that key for an administrator.
func TestTheTimedJobsAdminAPIIsUnderAdminV1ForTheServiceRoleOnly(t *testing.T) {
	r := schedulesRig(t)
	for _, call := range []struct{ method, target string }{
		{http.MethodGet, "/admin/v1/schedules"},
		{http.MethodPost, "/admin/v1/schedules/poll/run"},
	} {
		if rec := r.do(call.method, call.target, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without the key: status = %d, want 401", call.method, call.target, rec.Code)
		}
	}
	rec := r.do(http.MethodGet, "/admin/v1/schedules", asServiceRole)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"poll"`) {
		t.Fatalf("GET /admin/v1/schedules: status = %d, body %s, want the job list", rec.Code, rec.Body.String())
	}
	rec = r.do(http.MethodPost, "/admin/v1/schedules/poll/run", asServiceRole)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "off for the test") {
		t.Errorf("POST run: status = %d, body %s, want 503 with the reason jobs are off", rec.Code, rec.Body.String())
	}
	if _, reached := r.lastHit(); reached {
		t.Error("a timed jobs request reached an upstream; the service answers it itself")
	}
}
