package studioauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/supatype/server/internal/studiobootstrap"
)

const storedPublishing = `{"publishing": {"draftVisibility": ["admin", "editor"], "previewMaxProjectTtl": 3600}}`

func storedConfig(body string, err error) Config {
	return Config{
		AdminConfigPath: "nowhere/admin-config.json",
		StoredAdminConfig: func(context.Context) ([]byte, error) {
			return []byte(body), err
		},
	}
}

// A managed gateway has no admin-config.json, so the publishing block must come from the copy a
// push recorded in the database. Reading only the file answered 501 for every Cloud project.
func TestPublishingSettingsComeFromTheStoredCopyWhenThereIsNoFile(t *testing.T) {
	settings, err := storedConfig(storedPublishing, nil).publishingSettings(context.Background())
	if err != nil {
		t.Fatalf("a stored publishing block must be enough: %v", err)
	}
	if !settings.RoleSeesDrafts("editor") || settings.MaxProjectTTL != 3600 {
		t.Errorf("settings not read from the stored copy: %+v", settings)
	}
}

// Cloud syncs the effective publishing settings into the stored admin config's publishing block.
func TestStoredPublishingBlockCarriesEveryEffectiveSetting(t *testing.T) {
	body := `{"publishing":{"draftVisibility":["owner","admin"],"previewDefaultTtl":120,"previewMaxRecordTtl":600,"previewMaxProjectTtl":300,"previewAllowProjectScope":false}}`
	settings, err := storedConfig(body, nil).publishingSettings(context.Background())
	if err != nil {
		t.Fatalf("stored publishing block: %v", err)
	}
	if !settings.RoleSeesDrafts("owner") || settings.RoleSeesDrafts("editor") {
		t.Errorf("draft visibility = %v", settings.DraftVisibility)
	}
	if settings.DefaultTTL != 120 || settings.MaxRecordTTL != 600 || settings.MaxProjectTTL != 300 || settings.AllowProjectScope {
		t.Errorf("settings = %+v", settings)
	}
}

func TestStoredPublishingBlockFromOlderCloudDefaultsMissingBounds(t *testing.T) {
	body := `{"publishing":{"draftVisibility":["admin"]}}`
	settings, err := storedConfig(body, nil).publishingSettings(context.Background())
	if err != nil {
		t.Fatalf("stored publishing block: %v", err)
	}
	if settings.DefaultTTL != defaultPreviewTTL || settings.MaxRecordTTL != defaultMaxRecordTTL || settings.MaxProjectTTL != defaultMaxProjectTTL || !settings.AllowProjectScope {
		t.Errorf("defaults not applied: %+v", settings)
	}
}

func TestRoleSeesDraftsFromTheStoredCopy(t *testing.T) {
	c := storedConfig(storedPublishing, nil)
	if !roleSeesDrafts(context.Background(), "editor", c) {
		t.Error("editor is on the stored visibility list")
	}
	if roleSeesDrafts(context.Background(), "viewer", c) {
		t.Error("viewer is not on the stored visibility list")
	}
}

func TestStoredCopyWithNoPublishingBlockStillMeansNoDrafts(t *testing.T) {
	c := storedConfig(`{"adminRoles": ["admin"]}`, nil)
	if _, err := c.publishingSettings(context.Background()); !errors.Is(err, errNoPublishing) {
		t.Fatalf("err = %v, want errNoPublishing", err)
	}
}

func TestMintPreviewLinkNoLongerAnswers501WhenOnlyTheDatabaseHoldsTheConfig(t *testing.T) {
	c := storedConfig(storedPublishing, nil)
	req := httptest.NewRequest(http.MethodPost, "/studio/preview-links", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	mintPreviewLink(rec, req, c)
	if rec.Code == http.StatusNotImplemented {
		t.Fatalf("got 501 with a stored publishing block: %s", rec.Body.String())
	}
}

func TestAnOutageReadingTheConfigIs503NotNoVersionedModels(t *testing.T) {
	c := storedConfig("", errors.New("connection refused"))
	req := httptest.NewRequest(http.MethodPost, "/studio/preview-links", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	mintPreviewLink(rec, req, c)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

func TestReadFineWithNoPublishingBlockStays501(t *testing.T) {
	c := storedConfig(`{"adminRoles": ["admin"]}`, nil)
	req := httptest.NewRequest(http.MethodPost, "/studio/preview-links", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	mintPreviewLink(rec, req, c)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", rec.Code)
	}
}

func TestAdminRolesComeFromTheStoredCopy(t *testing.T) {
	c := storedConfig(`{"adminRoles": ["pushed_admin"]}`, nil)
	c.AdminRoles = []string{"boot_admin"}
	if got := c.adminRoles(context.Background()); len(got) != 1 || got[0] != "pushed_admin" {
		t.Fatalf("roles = %v, want the stored ones", got)
	}
}

func TestAdminRolesFallBackToBootRolesWhenTheStoredCopyCannotSpeak(t *testing.T) {
	boot := []string{"boot_admin"}
	for name, c := range map[string]Config{
		"outage":      storedConfig("", errors.New("down")),
		"no roles":    storedConfig(`{"publishing": {}}`, nil),
		"bad json":    storedConfig(`{`, nil),
		"no database": {AdminConfigPath: "nowhere.json"},
	} {
		c.AdminRoles = boot
		if got := c.adminRoles(context.Background()); len(got) != 1 || got[0] != "boot_admin" {
			t.Errorf("%s: roles = %v, want boot roles", name, got)
		}
	}
}

func TestCachedAdminConfigLoadsOnceWithinTheTTLAndNeverCachesFailures(t *testing.T) {
	calls := 0
	fail := true
	cached := CachedAdminConfig(func(context.Context) ([]byte, error) {
		calls++
		if fail {
			return nil, errors.New("down")
		}
		return []byte(`{}`), nil
	}, time.Hour)
	_, _ = cached(context.Background())
	_, _ = cached(context.Background())
	if calls != 2 {
		t.Fatalf("a failure was cached: %d calls", calls)
	}
	fail = false
	_, _ = cached(context.Background())
	_, _ = cached(context.Background())
	if calls != 3 {
		t.Fatalf("a success was not cached: %d calls", calls)
	}
}

func TestCachedAdminConfigKeepsANotPushedYetAnswerForTheTTL(t *testing.T) {
	calls := 0
	cached := CachedAdminConfig(func(context.Context) ([]byte, error) {
		calls++
		return nil, studiobootstrap.ErrNoSchemaState
	}, time.Hour)
	for i := 0; i < 3; i++ {
		if _, err := cached(context.Background()); !errors.Is(err, studiobootstrap.ErrNoSchemaState) {
			t.Fatalf("err = %v, want ErrNoSchemaState", err)
		}
	}
	if calls != 1 {
		t.Fatalf("%d loads, want 1: not pushed yet is kept for the TTL", calls)
	}
}

func TestCachedAdminConfigLoadsOutsideTheLockAndOncePerBurst(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 8)
	cached := CachedAdminConfig(func(context.Context) ([]byte, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return []byte(`{}`), nil
	}, time.Hour)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := cached(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	<-started
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d concurrent loads, want 1", n)
	}
}

func TestCachedAdminConfigCallerCanLeaveWhileTheLoadRuns(t *testing.T) {
	release := make(chan struct{})
	cached := CachedAdminConfig(func(context.Context) ([]byte, error) {
		<-release
		return []byte(`{}`), nil
	}, time.Hour)
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cached(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
