package studioauth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The Cloud control plane checks a member itself and then calls the project's gateway with the
// service role key, naming the member's Studio role and id in headers. The server applies the same
// rules it applies to a signed-in member of that role. These use no database: a caller that is
// admitted goes on to need one and answers 503, a caller that is refused never gets that far.

const (
	svcKey   = "service-role-key"
	svcActor = "11111111-1111-1111-1111-111111111111"
)

func svcConfig(t *testing.T, visibility, extra string) Config {
	t.Helper()
	body := `{"publishing": {"draftVisibility": [` + visibility + `]` + extra + `}}`
	return Config{
		JWTSecret:       testSecret,
		ServiceRoleKey:  svcKey,
		AdminRoles:      DefaultAdminRoles,
		AdminConfigPath: writeAdminConfig(t, body),
	}
}

func svcRequest(method, target, bearer, role, actor string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(`{}`))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if role != "" {
		req.Header.Set(StudioRoleHeader, role)
	}
	if actor != "" {
		req.Header.Set(StudioActorHeader, actor)
	}
	return req
}

func TestServiceRoleMintsARecordLinkAsTheNamedMember(t *testing.T) {
	cfg := svcConfig(t, `"admin","developer"`, "")
	req := svcRequest(http.MethodPost, "/admin/preview-links", svcKey, "developer", svcActor)
	rec := httptest.NewRecorder()

	role, sub, ok := requirePreviewMinter(rec, req, cfg, PreviewScopeRecord, mustSettings(t, cfg))
	if !ok {
		t.Fatalf("refused: %d %s", rec.Code, rec.Body.String())
	}
	if role != "developer" || sub != svcActor {
		t.Errorf("role, sub = %q, %q; want developer and the header id (CreatedBy)", role, sub)
	}
}

func TestServiceRoleIsJudgedByTheNamedRolesRules(t *testing.T) {
	cfg := svcConfig(t, `"admin","developer"`, "")
	for _, tc := range []struct {
		name  string
		role  string
		scope PreviewScope
		want  int // 0 means admitted
	}{
		{"record, role that sees drafts", "admin", PreviewScopeRecord, 0},
		{"record, role that cannot see drafts", "editor", PreviewScopeRecord, http.StatusForbidden},
		{"project, elevated role", "developer", PreviewScopeProject, 0},
		{"project, role without schema view", "editor", PreviewScopeProject, http.StatusForbidden},
		{"missing role", "", PreviewScopeRecord, http.StatusForbidden},
		{"unknown role", "superuser", PreviewScopeRecord, http.StatusForbidden},
		{"role differing only by case", "Admin", PreviewScopeRecord, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := svcRequest(http.MethodPost, "/admin/preview-links", svcKey, tc.role, svcActor)
			rec := httptest.NewRecorder()
			_, _, ok := requirePreviewMinter(rec, req, cfg, tc.scope, mustSettings(t, cfg))
			if ok != (tc.want == 0) {
				t.Fatalf("admitted = %v, want %v (%d %s)", ok, tc.want == 0, rec.Code, rec.Body.String())
			}
			if !ok && rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestServiceRoleActorIdMustBeAUserId(t *testing.T) {
	cfg := svcConfig(t, `"admin"`, "")
	for actor, want := range map[string]bool{
		svcActor:      true,
		"":            false, // every relayed link must be attributable
		"not-a-uuid":  false,
		"1' OR '1'--": false,
	} {
		req := svcRequest(http.MethodPost, "/admin/preview-links", svcKey, "admin", actor)
		rec := httptest.NewRecorder()
		_, sub, ok := requirePreviewMinter(rec, req, cfg, PreviewScopeRecord, mustSettings(t, cfg))
		if ok != want {
			t.Errorf("actor %q: admitted = %v, want %v", actor, ok, want)
		}
		if ok && sub != actor {
			t.Errorf("actor %q: sub = %q", actor, sub)
		}
	}
}

func TestIdentityHeadersGiveNoBenefitWithoutTheServiceRoleKey(t *testing.T) {
	cfg := svcConfig(t, `"admin"`, "")
	for _, bearer := range []string{"", "service-role-key2", "not.a.jwt"} {
		req := svcRequest(http.MethodPost, "/admin/preview-links", bearer, "admin", svcActor)
		rec := httptest.NewRecorder()
		if _, _, ok := requirePreviewMinter(rec, req, cfg, PreviewScopeRecord, mustSettings(t, cfg)); ok {
			t.Errorf("bearer %q with identity headers was admitted", bearer)
		}
		want := ResolveAccess(svcRequest(http.MethodPost, "/admin/preview-links", bearer, "", ""), cfg)
		if rec.Code != refusalStatus(want) {
			t.Errorf("bearer %q: status %d, want the same refusal as without headers (%d)",
				bearer, rec.Code, refusalStatus(want))
		}
	}
}

func TestServiceRoleListsRevokesOneAndRevokesAll(t *testing.T) {
	cfg := svcConfig(t, `"admin"`, "")
	revokeID := previewIDPrefix + "abc"
	for _, tc := range []struct {
		name, method, target string
		role                 string
		admitted             bool
	}{
		{"list", http.MethodGet, "/admin/preview-links?model=posts&recordId=" + svcActor, "admin", true},
		{"list, role that cannot see drafts", http.MethodGet, "/admin/preview-links?model=posts&recordId=" + svcActor, "editor", false},
		{"revoke one", http.MethodPost, "/admin/preview-links/" + revokeID + "/revoke", "admin", true},
		{"revoke one, role that cannot see drafts", http.MethodPost, "/admin/preview-links/" + revokeID + "/revoke", "editor", false},
		{"revoke all", http.MethodPost, "/admin/preview-links/revoke", "admin", true},
		{"revoke all, role without schema view", http.MethodPost, "/admin/preview-links/revoke", "editor", false},
		{"revoke all, no role", http.MethodPost, "/admin/preview-links/revoke", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			PreviewAPI(cfg).ServeHTTP(rec, svcRequest(tc.method, tc.target, svcKey, tc.role, svcActor))
			refused := rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized
			if refused == tc.admitted {
				t.Errorf("status %d %s; admitted should be %v", rec.Code, rec.Body.String(), tc.admitted)
			}
		})
	}
}

func TestProjectScopeSwitchedOffStillBindsTheServiceRole(t *testing.T) {
	cfg := svcConfig(t, `"admin"`, `, "previewAllowProjectScope": false`)
	req := svcRequest(http.MethodPost, "/admin/preview-links", svcKey, "admin", svcActor)
	rec := httptest.NewRecorder()
	if _, _, ok := requirePreviewMinter(rec, req, cfg, PreviewScopeProject, mustSettings(t, cfg)); ok {
		t.Error("a project that switched project links off admitted one for the service role")
	}
}

func TestPreviewResolveIgnoresIdentityHeaders(t *testing.T) {
	// The exchange is unauthenticated and its only input is the code. Headers naming a role must
	// change nothing: a bad code is the same 404 with or without them.
	cfg := svcConfig(t, `"admin"`, "")
	status := func(withHeaders bool) int {
		req := httptest.NewRequest(http.MethodPost, "/preview-links/resolve", strings.NewReader(`{"code":"pl_x.y"}`))
		if withHeaders {
			req.Header.Set("Authorization", "Bearer "+svcKey)
			req.Header.Set(StudioRoleHeader, "admin")
			req.Header.Set(StudioActorHeader, svcActor)
		}
		rec := httptest.NewRecorder()
		PreviewResolveAPI(cfg).ServeHTTP(rec, req)
		return rec.Code
	}
	if a, b := status(false), status(true); a != b {
		t.Errorf("status %d without headers, %d with them", a, b)
	}
}

func mustSettings(t *testing.T, c Config) PublishingSettings {
	t.Helper()
	s, err := c.publishingSettings(t.Context())
	if err != nil {
		t.Fatalf("settings: %v", err)
	}
	return s
}

// A project link and revoke-all reach every draft in the project, so they are project
// administration (owner, admin, developer), not schema reading: a viewer can read the schema and
// must be able to do neither.
func TestViewerCannotMintProjectLinkOrRevokeAll(t *testing.T) {
	cfg := svcConfig(t, `"admin","developer","viewer"`, "")
	cfg.StudioRole = func(string) (string, bool) { return "viewer", true }
	member := signClaims(map[string]any{"sub": svcActor, "exp": time.Now().Add(time.Hour).Unix()})

	for _, tc := range []struct{ name, bearer, role string }{
		{"signed-in member", member, ""},
		{"service role naming viewer", svcKey, "viewer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mint := svcRequest(http.MethodPost, "/admin/preview-links", tc.bearer, tc.role, svcActor)
			rec := httptest.NewRecorder()
			if _, _, ok := requirePreviewMinter(rec, mint, cfg, PreviewScopeProject, mustSettings(t, cfg)); ok || rec.Code != http.StatusForbidden {
				t.Errorf("project link: admitted = %v, status %d; want 403", ok, rec.Code)
			}

			revoke := svcRequest(http.MethodPost, "/admin/preview-links/revoke", tc.bearer, tc.role, svcActor)
			rec = httptest.NewRecorder()
			PreviewAPI(cfg).ServeHTTP(rec, revoke)
			if rec.Code != http.StatusForbidden {
				t.Errorf("revoke all: status %d %s; want 403", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestServiceRoleWithoutAnActorIsRefused(t *testing.T) {
	cfg := svcConfig(t, `"admin"`, "")
	req := svcRequest(http.MethodPost, "/admin/preview-links", svcKey, "admin", "")
	rec := httptest.NewRecorder()
	if _, _, ok := requirePreviewMinter(rec, req, cfg, PreviewScopeRecord, mustSettings(t, cfg)); ok || rec.Code != http.StatusForbidden {
		t.Errorf("no actor: admitted = %v, status %d; want 403", ok, rec.Code)
	}
}
