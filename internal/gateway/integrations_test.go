package gateway

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/integrations/connections"
	eventsync "github.com/supatype/server/internal/integrations/sync"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

// testEncryption is a database encryption setting with a usable key, built at run time.
func testEncryption(encrypt bool) conf.DatabaseEncryptionConfiguration {
	key := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	return conf.DatabaseEncryptionConfiguration{
		Encrypt:         encrypt,
		EncryptionKeyID: "k1",
		EncryptionKey:   key,
		DecryptionKeys:  map[string]string{"k1": key},
	}
}

// The integrations service seals connection keys with the same database encryption settings the
// auth part of the server loaded.
func TestIntegrationsDepsCarryTheDatabaseEncryption(t *testing.T) {
	cases := map[string]struct {
		encrypt bool
		keyID   string
	}{
		"encryption on":  {true, "k1"},
		"encryption off": {false, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			deps, err := integrationsDeps(&config.Config{}, testEncryption(tc.encrypt), "", nil, false, false)
			if err != nil {
				t.Fatalf("integrationsDeps: %v", err)
			}
			if deps.Cipher == nil {
				t.Fatal("no cipher was passed, so the service would run with encryption off")
			}
			if deps.Cipher.Enabled() != tc.encrypt || deps.Cipher.KeyID() != tc.keyID {
				t.Fatalf("cipher enabled=%v key id=%q, want enabled=%v key id=%q",
					deps.Cipher.Enabled(), deps.Cipher.KeyID(), tc.encrypt, tc.keyID)
			}
		})
	}
}

// With encryption on a key is sealed, with it off nothing is stored plain.
func TestIntegrationsCipherSealsOnlyWhenEncryptionIsOn(t *testing.T) {
	on, err := integrationsDeps(&config.Config{}, testEncryption(true), "", nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := on.Cipher.Seal("row", "purpose", []byte("secret-value")); err != nil {
		t.Fatalf("Seal with encryption on: %v", err)
	}
	off, err := integrationsDeps(&config.Config{}, testEncryption(false), "", nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := off.Cipher.Seal("row", "purpose", []byte("secret-value")); !errors.Is(err, connections.ErrEncryptionKeyMissing) {
		t.Fatalf("Seal with encryption off = %v, want ErrEncryptionKeyMissing", err)
	}
}

// A setting the cipher cannot use is an error naming the settings, and no service is built.
func TestNewIntegrationsServiceRefusesAnUnusableEncryption(t *testing.T) {
	enc := testEncryption(true)
	enc.EncryptionKeyID = ""
	svc, err := newIntegrationsService(&config.Config{}, enc, "", nil, false, false)
	if err == nil || svc != nil {
		t.Fatalf("got %v, %v; want an error and no service", svc, err)
	}
	if !strings.Contains(err.Error(), "database encryption settings") {
		t.Fatalf("err = %v, want it to name the database encryption settings", err)
	}
}

func TestNewIntegrationsServiceBuildsTheService(t *testing.T) {
	svc, err := newIntegrationsService(&config.Config{}, testEncryption(true), "", nil, false, false)
	if err != nil || svc == nil {
		t.Fatalf("got %v, %v; want a service", svc, err)
	}
}

// A transform or handlers hook of an integration is called on the worker the after hooks use, under
// the hooks route, through the manifest held at the time of the call.
func TestIntegrationsDepsCarryAHookRunnerOnTheHookWorker(t *testing.T) {
	var path string
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer worker.Close()
	cfg := &config.Config{FunctionsWorkerURL: worker.URL, JWTSecret: "s", ServiceRoleKey: "service-role-key"}
	deps, err := integrationsDeps(cfg, testEncryption(false), "", func() *proxy.RouteManifest { return &proxy.RouteManifest{} }, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := deps.ServiceRoleKey(); got != cfg.ServiceRoleKey {
		t.Errorf("ServiceRoleKey() = %q, want %q", got, cfg.ServiceRoleKey)
	}
	if _, err := deps.Hooks.Call(context.Background(), "on-order", []byte(`{}`)); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if path != "/"+modelhooks.HooksRoutePrefix+"on-order" {
		t.Errorf("hook path = %q", path)
	}
}

func TestIntegrationsDepsCarryTheAddressGuardSetting(t *testing.T) {
	for _, allow := range []bool{false, true} {
		deps, err := integrationsDeps(&config.Config{IntegrationsAllowPrivateAddresses: allow}, testEncryption(false), "", nil, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if deps.AllowPrivateAddresses != allow {
			t.Errorf("AllowPrivateAddresses = %v, want %v", deps.AllowPrivateAddresses, allow)
		}
	}
}

// A connection's setup and catch-up hooks get longer than a hook for one event, and the address and
// the person a request acts for reach the service.
func TestIntegrationsDepsCarryWhatAPastedConnectionNeeds(t *testing.T) {
	deps, err := integrationsDeps(&config.Config{}, testEncryption(true), "https://shop.example.com", nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	long, _ := deps.LongHooks.(eventsync.DispatcherCaller)
	short, _ := deps.Hooks.(eventsync.DispatcherCaller)
	if long.TimeoutMs != 60_000 || short.TimeoutMs != 0 || deps.PublicURL != "https://shop.example.com" {
		t.Errorf("long %d, short %d, address %q", long.TimeoutMs, short.TimeoutMs, deps.PublicURL)
	}
	req := httptest.NewRequest(http.MethodPut, "/", nil)
	req.Header.Set(studioauth.StudioActorHeader, "user-7")
	if got := deps.Actor(req); got != "user-7" {
		t.Errorf("actor = %q", got)
	}
}

func TestIntegrationsDepsSayWhetherThisIsProduction(t *testing.T) {
	for _, nonProd := range []bool{true, false} {
		deps, err := integrationsDeps(&config.Config{NonProd: config.StrictBool(nonProd)}, testEncryption(false), "", nil, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if deps.NonProduction != nonProd {
			t.Errorf("NonProduction = %v, want %v", deps.NonProduction, nonProd)
		}
	}
}
