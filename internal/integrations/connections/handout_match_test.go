package connections

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/store"
)

func answerTenant(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Key    string `json:"key"`
		Tenant string `json:"tenant"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Key != plainKey {
		t.Errorf("key = %q", got.Key)
	}
	return got.Tenant
}

func TestHandoutAnswersWithTheTenantForATenantBody(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	rig.save("acme", "one.example.test", nil)
	if got := answerTenant(t, rig.ok("acme", `{"tenant":"one.example.test"}`)); got != "one.example.test" {
		t.Errorf("tenant = %q", got)
	}
}

func TestHandoutResolvesAMatchToTheOneConnectionHoldingTheValue(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	savedTenant(t, rig, "one.example.test", map[string]any{"account_id": "acct-42"})
	savedTenant(t, rig, "two.example.test", map[string]any{"account_id": "acct-7"})
	rec := rig.ok("acme", `{"match":{"account_id":"acct-42"}}`)
	if got := answerTenant(t, rec); got != "one.example.test" {
		t.Errorf("tenant = %q, want one.example.test", got)
	}
	if !strings.Contains(rec.Body.String(), `"baseUrl":"https://one.example.test/api/v1"`) {
		t.Errorf("the base URL should be the resolved tenant's: %s", rec.Body.String())
	}
}

func TestAMatchValueMayBeANumberAndMatchesItsTextForm(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	savedTenant(t, rig, "one.example.test", map[string]any{"account_id": json.Number("42")})
	if got := answerTenant(t, rig.ok("acme", `{"match":{"account_id":42}}`)); got != "one.example.test" {
		t.Errorf("tenant = %q", got)
	}
	if got := answerTenant(t, rig.ok("acme", `{"match":{"account_id":"42"}}`)); got != "one.example.test" {
		t.Errorf("tenant = %q", got)
	}
}

func TestAMatchWithNoHolderIsNoConnectionAndASharedValueIsAmbiguous(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	savedTenant(t, rig, "one.example.test", map[string]any{"account_id": "acct-42"})
	savedTenant(t, rig, "two.example.test", map[string]any{"account_id": "acct-42"})
	wantError(t, rig.ok("acme", `{"match":{"account_id":"nobody"}}`), http.StatusNotFound, "no_connection")
	wantError(t, rig.ok("acme", `{"match":{"account_id":"acct-42"}}`), http.StatusConflict, "ambiguous_match")
}

func TestAMatchOnlyFindsActiveConnections(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	savedTenant(t, rig, "one.example.test", map[string]any{"account_id": "acct-42"})
	rig.st.mu.Lock()
	rig.st.rows["acme|one.example.test"].State = store.ConnectionNeedsReauth
	rig.st.mu.Unlock()
	wantError(t, rig.ok("acme", `{"match":{"account_id":"acct-42"}}`), http.StatusNotFound, "no_connection")
}

func TestABodyMustNameExactlyOneOfTenantAndMatch(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	savedTenant(t, rig, "one.example.test", map[string]any{"account_id": "acct-42"})
	for name, body := range map[string]string{
		"both":               `{"tenant":"one.example.test","match":{"account_id":"acct-42"}}`,
		"both, empty tenant": `{"tenant":"","match":{"account_id":"acct-42"}}`,
		"empty match":        `{"match":{}}`,
		"two names":          `{"match":{"account_id":"acct-42","plan":"pro"}}`,
		"empty name":         `{"match":{"":"acct-42"}}`,
		"empty value":        `{"match":{"account_id":""}}`,
		"object value":       `{"match":{"account_id":{"a":1}}}`,
		"list value":         `{"match":{"account_id":["a"]}}`,
		"null value":         `{"match":{"account_id":null}}`,
		"boolean value":      `{"match":{"account_id":true}}`,
		"match is not a map": `{"match":"acct-42"}`,
		"tenant is a number": `{"tenant":5}`,
		"not json":           `nope`,
	} {
		rec := rig.ok("acme", body)
		if rec.Code != http.StatusBadRequest || errCode(t, rec).Code != "invalid_request" {
			t.Errorf("%s: answer = %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

func TestANullMatchIsTheSameAsNoMatch(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	rig.save("acme", "one.example.test", nil)
	if got := answerTenant(t, rig.ok("acme", `{"tenant":"one.example.test","match":null}`)); got != "one.example.test" {
		t.Errorf("tenant = %q", got)
	}
}

func TestAMatchThatCannotBeReadFromTheStoreIsAServerError(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	savedTenant(t, rig, "one.example.test", map[string]any{"account_id": "acct-42"})
	rig.st.failNth("holding", 1)
	wantError(t, rig.ok("acme", `{"match":{"account_id":"acct-42"}}`), http.StatusInternalServerError, "internal_error")
}

func TestAMatchOnAnIntegrationWithNoConnectionSettingsIsNoConnection(t *testing.T) {
	rig := newHandoutRig(t, mapSecrets{})
	wantError(t, rig.ok("nokey", `{"match":{"account_id":"acct-42"}}`), http.StatusNotFound, "no_connection")
}
