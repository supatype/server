package studioauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/proxy"
)

func manifestWithModels(models map[string]proxy.ModelMeta) func(*http.Request) *proxy.RouteManifest {
	return func(*http.Request) *proxy.RouteManifest { return &proxy.RouteManifest{Models: models} }
}

func getModels(t *testing.T, c Config, manifest func(*http.Request) *proxy.RouteManifest, method, token string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	ModelsHandler(c, manifest).ServeHTTP(rec, studioRequest(method, "/studio/models", token))
	return rec
}

func memberToken(t *testing.T) string {
	t.Helper()
	return bearer(t, jwt.MapClaims{"sub": "user-1", "role": "authenticated"})
}

func TestModelsServesTheManifestMapToAReader(t *testing.T) {
	manifest := manifestWithModels(map[string]proxy.ModelMeta{"Post": {Label: "Posts", Versions: true}})
	rec := getModels(t, membershipConfig("viewer"), manifest, http.MethodGet, memberToken(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var got map[string]proxy.ModelMeta
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["Post"].Label != "Posts" || !got["Post"].Versions {
		t.Fatalf("map not served: %v", got)
	}
}

func TestModelsIsAnEmptyObjectWhenThereAreNone(t *testing.T) {
	for name, manifest := range map[string]func(*http.Request) *proxy.RouteManifest{
		"no models":   manifestWithModels(nil),
		"no manifest": func(*http.Request) *proxy.RouteManifest { return nil },
	} {
		rec := getModels(t, membershipConfig("admin"), manifest, http.MethodGet, memberToken(t))
		if rec.Code != http.StatusOK || rec.Body.String() != "{}\n" && rec.Body.String() != "{}" {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Body)
		}
	}
}

func TestModelsRefusesNonMembersAndMissingTokens(t *testing.T) {
	manifest := manifestWithModels(map[string]proxy.ModelMeta{"Post": {}})
	if rec := getModels(t, membershipConfig(""), manifest, http.MethodGet, memberToken(t)); rec.Code != http.StatusForbidden {
		t.Errorf("non-member: %d, want 403", rec.Code)
	}
	if rec := getModels(t, membershipConfig("admin"), manifest, http.MethodGet, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d, want 401", rec.Code)
	}
}

func TestModelsIsGETOnly(t *testing.T) {
	rec := getModels(t, membershipConfig("admin"), manifestWithModels(nil), http.MethodPost, memberToken(t))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d, want 405", rec.Code)
	}
}

func TestModelsRefusesARoleThisDeploymentDoesNotKnow(t *testing.T) {
	cfg := membershipConfig("billing")
	rec := getModels(t, cfg, manifestWithModels(map[string]proxy.ModelMeta{"Post": {}}), http.MethodGet, memberToken(t))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("an unrecognised role got the models")
	}
}
