package studioauth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
)

// Who may do what to content rebuilds, per role of the shared matrix: reading needs read, "Rebuild
// now" needs deploy or write (decided 2026-12-13), and test and resume need deploy.
func TestSiteRebuildAccessFollowsTheRoleMatrix(t *testing.T) {
	token := signClaims(jwt.MapClaims{"sub": "user-1", "exp": time.Now().Add(time.Hour).Unix()})
	type allowed struct{ read, now, deploy, service bool }
	for role, want := range map[string]allowed{
		"admin":     {true, true, true, false},
		"developer": {true, true, true, false},
		"editor":    {true, true, false, false},
		"viewer":    {true, false, false, false},
		"unknown":   {false, false, false, false},
	} {
		cfg := Config{
			JWTSecret:      testSecret,
			ServiceRoleKey: "service-role-key",
			AdminRoles:     DefaultAdminRoles,
			StudioRole:     func(string) (string, bool) { return role, true },
		}
		for need, wantOK := range map[SiteRebuildNeed]bool{RebuildRead: want.read, RebuildNow: want.now, RebuildDeploy: want.deploy, RebuildServiceOnly: want.service} {
			req := httptest.NewRequest(http.MethodGet, "/admin/site-rebuilds", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			who, got := SiteRebuildAccess(cfg)(rec, req, need)
			if got != wantOK {
				t.Errorf("%s need %d: allowed = %v, want %v", role, need, got, wantOK)
			}
			if got && who != "user-1" {
				t.Errorf("%s need %d: who = %q, want the Studio user id", role, need, who)
			}
			if !got && rec.Code != http.StatusForbidden {
				t.Errorf("%s need %d: refusal status = %d, want 403", role, need, rec.Code)
			}
		}
	}
}

// A service-only route answers 401 to a call with no credential and 403 to one that has a credential
// but not the key.
func TestSiteRebuildServiceOnlyRefusalsAre401WithNoCredentialAnd403WithAnother(t *testing.T) {
	token := signClaims(jwt.MapClaims{"sub": "user-1", "exp": time.Now().Add(time.Hour).Unix()})
	cfg := Config{JWTSecret: testSecret, ServiceRoleKey: "service-role-key", AdminRoles: DefaultAdminRoles, StudioRole: func(string) (string, bool) { return "admin", true }}
	for bearer, want := range map[string]int{"": http.StatusUnauthorized, token: http.StatusForbidden} {
		req := httptest.NewRequest(http.MethodPost, "/admin/site-rebuilds/x/deployed", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		SiteRebuildAccess(cfg)(rec, req, RebuildServiceOnly)
		if rec.Code != want {
			t.Errorf("bearer given %v: status = %d, want %d", bearer != "", rec.Code, want)
		}
	}
}

func TestSiteRebuildAccessAdmitsTheServiceRoleKeyForEveryNeedAndNothingLikeIt(t *testing.T) {
	cfg := Config{JWTSecret: testSecret, ServiceRoleKey: "service-role-key", AdminRoles: DefaultAdminRoles}
	for _, need := range []SiteRebuildNeed{RebuildRead, RebuildNow, RebuildDeploy, RebuildServiceOnly} {
		for bearer, want := range map[string]bool{"service-role-key": true, "service-role-key2": false, "": false} {
			req := httptest.NewRequest(http.MethodPost, "/admin/site-rebuilds", nil)
			if bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
			who, got := SiteRebuildAccess(cfg)(httptest.NewRecorder(), req, need)
			if got != want {
				t.Errorf("need %d bearer %q: allowed = %v, want %v", need, bearer, got, want)
			}
			if got && who != SiteRebuildCLI {
				t.Errorf("who = %q, want %q", who, SiteRebuildCLI)
			}
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/site-rebuilds", nil)
	req.Header.Set("Authorization", "Bearer ")
	if _, ok := SiteRebuildAccess(Config{JWTSecret: testSecret})(httptest.NewRecorder(), req, RebuildRead); ok {
		t.Error("an empty bearer must not match an unset key")
	}
}

// The control plane calls as the project and names the member in the identity headers, so the row's
// requested_by is the person. Admission does not depend on the headers, and without the key they mean
// nothing.
func TestSiteRebuildAccessNamesTheMemberAServiceRoleCallRelays(t *testing.T) {
	cfg := Config{JWTSecret: testSecret, ServiceRoleKey: svcKey, AdminRoles: DefaultAdminRoles}
	for name, tc := range map[string]struct{ role, actor, want string }{
		"relayed member":     {"editor", svcActor, svcActor},
		"no headers":         {"", "", SiteRebuildCLI},
		"role only":          {"editor", "", SiteRebuildCLI},
		"actor only":         {"", svcActor, SiteRebuildCLI},
		"unknown role":       {"owner-of-everything", svcActor, SiteRebuildCLI},
		"actor is not an id": {"editor", "someone-else", SiteRebuildCLI},
	} {
		for _, need := range []SiteRebuildNeed{RebuildRead, RebuildNow, RebuildDeploy, RebuildServiceOnly} {
			req := svcRequest(http.MethodPost, "/admin/site-rebuilds", svcKey, tc.role, tc.actor)
			who, ok := SiteRebuildAccess(cfg)(httptest.NewRecorder(), req, need)
			if !ok {
				t.Errorf("%s need %d: the service role key was refused", name, need)
			}
			if who != tc.want {
				t.Errorf("%s need %d: who = %q, want %q", name, need, who, tc.want)
			}
		}
	}
	req := svcRequest(http.MethodPost, "/admin/site-rebuilds", "wrong-key", "admin", svcActor)
	if _, ok := SiteRebuildAccess(cfg)(httptest.NewRecorder(), req, RebuildRead); ok {
		t.Error("identity headers without the key admitted a caller")
	}
}

// A need the function does not know is refused for every role: it fails closed, so a route added
// with a new need and no rule here is never open by accident.
func TestAnUnknownNeedIsRefusedForEveryPermission(t *testing.T) {
	all := StudioPermissions{Read: true, Write: true, Deploy: true}
	for _, need := range []SiteRebuildNeed{RebuildServiceOnly, SiteRebuildNeed(99)} {
		if rebuildPermitted(all, need) {
			t.Errorf("need %v was permitted to a role that can do everything else", need)
		}
	}
}
