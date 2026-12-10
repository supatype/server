package studioauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Preview links to a record of a model keyed on several fields. The database half (the stored row, and
// listing it back) needs a real Postgres and is in preview_links_db_test.go; these run without one.

// noDatabaseConfig is an admin's config with no database, so a request that gets past its own
// validation stops at the revocation counter with a 503, which tells it from the 400s before it.
func noDatabaseConfig(t *testing.T) Config {
	t.Helper()
	c := membershipConfig("admin")
	c.AdminConfigPath = writeAdminConfig(t, previewConfig(`["admin","editor"]`, true))
	return c
}

func previewAsAdmin(t *testing.T, method, target, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer(t, jwt.MapClaims{"sub": guardCaller, "role": "authenticated"}))
	rec := httptest.NewRecorder()
	PreviewAPI(noDatabaseConfig(t)).ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

const counterUnreadable = "could not read the preview revocation counter"

func TestAPreviewLinkIsMintedForACompositeRecord(t *testing.T) {
	for name, body := range map[string]string{
		"strings":         `{"model":"memberships","recordKey":{"org":"acme","seat":"3"}}`,
		"a number":        `{"model":"memberships","recordKey":{"org":"acme","seat":3}}`,
		"an explicit one": `{"model":"memberships","scope":"record","recordKey":{"seat":3,"org":"acme"},"ttl":60}`,
	} {
		code, got := previewAsAdmin(t, http.MethodPost, "/admin/preview-links", body)
		if code != http.StatusServiceUnavailable || !strings.Contains(got, counterUnreadable) {
			t.Errorf("%s: got %d %s, want it to pass validation and stop at the counter", name, code, got)
		}
	}
}

func TestAPreviewLinkRefusesARecordItCannotName(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"both":             {`{"model":"m","recordId":"x","recordKey":{"org":"a"}}`, "send recordId or recordKey, not both"},
		"neither":          {`{"model":"m"}`, "a record link needs a model and a recordId or recordKey"},
		"no model":         {`{"recordKey":{"org":"a"}}`, "a record link needs a model and a recordId or recordKey"},
		"a blank recordId": {`{"model":"m","recordId":" "}`, "a record link needs a model and a recordId or recordKey"},
		"a string key":     {`{"model":"m","recordKey":"acme"}`, "recordKey must be an object of strings or numbers"},
		"a list key":       {`{"model":"m","recordKey":["a"]}`, "recordKey must be an object of strings or numbers"},
		"an empty key":     {`{"model":"m","recordKey":{}}`, "recordKey must be an object of strings or numbers"},
		"a boolean part":   {`{"model":"m","recordKey":{"org":true}}`, "recordKey must be an object of strings or numbers"},
		"a null part":      {`{"model":"m","recordKey":{"org":null}}`, "recordKey must be an object of strings or numbers"},
		"a blank part":     {`{"model":"m","recordKey":{"org":" "}}`, "recordKey must be an object of strings or numbers"},
		"a nested part":    {`{"model":"m","recordKey":{"org":{"a":1}}}`, "recordKey must be an object of strings or numbers"},
		"a list part":      {`{"model":"m","recordKey":{"org":["a"]}}`, "recordKey must be an object of strings or numbers"},
	} {
		code, got := previewAsAdmin(t, http.MethodPost, "/admin/preview-links", tc.body)
		if code != http.StatusBadRequest || !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %d %s, want a 400 saying %q", name, code, got, tc.want)
		}
	}
}

func TestAProjectLinkIgnoresTheRecordItWasNotAskedAbout(t *testing.T) {
	code, got := previewAsAdmin(t, http.MethodPost, "/admin/preview-links", `{"scope":"project","recordKey":{"org":"a"},"recordId":"x"}`)
	if code != http.StatusServiceUnavailable || !strings.Contains(got, counterUnreadable) {
		t.Errorf("got %d %s", code, got)
	}
}

func TestListingLinksForACompositeRecordReadsItsKey(t *testing.T) {
	list := func(q url.Values) (int, string) {
		return previewAsAdmin(t, http.MethodGet, "/admin/preview-links?"+q.Encode(), "")
	}
	// Past validation, the read itself has no database and is a 503 of its own.
	for name, q := range map[string]url.Values{
		"by key":     {"model": {"memberships"}, "recordKey": {`{"org":"acme","seat":3}`}},
		"by record":  {"model": {"posts"}, "recordId": {"p1"}},
		"padded key": {"model": {"memberships"}, "recordKey": {` {"seat":"3","org":"acme"} `}},
	} {
		if code, got := list(q); code != http.StatusServiceUnavailable || !strings.Contains(got, "could not read the preview links") {
			t.Errorf("%s: got %d %s", name, code, got)
		}
	}
	for name, tc := range map[string]struct {
		q    url.Values
		want string
	}{
		"both":     {url.Values{"model": {"m"}, "recordId": {"x"}, "recordKey": {`{"org":"a"}`}}, "send recordId or recordKey, not both"},
		"neither":  {url.Values{"model": {"m"}}, "a model and a recordId or recordKey are required"},
		"no model": {url.Values{"recordKey": {`{"org":"a"}`}}, "a model and a recordId or recordKey are required"},
		"not JSON": {url.Values{"model": {"m"}, "recordKey": {`org=a`}}, "recordKey must be an object of strings or numbers"},
		"a list":   {url.Values{"model": {"m"}, "recordKey": {`["a"]`}}, "recordKey must be an object of strings or numbers"},
	} {
		if code, got := list(tc.q); code != http.StatusBadRequest || !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %d %s, want a 400 saying %q", name, code, got, tc.want)
		}
	}
}

func TestACompositeKeyIsStoredAsOneCanonicalText(t *testing.T) {
	want := `{"org":"acme","seat":"3"}`
	for name, raw := range map[string]string{
		"strings":     `{"org":"acme","seat":"3"}`,
		"a number":    `{"org":"acme","seat":3}`,
		"other order": `{"seat":3,"org":"acme"}`,
		"spaced":      ` { "seat" : "3" , "org" : "acme" } `,
	} {
		ref, err := parseRecordRef("", json.RawMessage(raw))
		if err != nil || ref.stored() != want {
			t.Errorf("%s: stored %q, %v, want %q", name, ref.stored(), err, want)
		}
	}
	if ref, _ := parseRecordRef("p1", nil); ref.stored() != "p1" || ref.Key != nil {
		t.Errorf("a one-field record changed shape: %+v", ref)
	}
}

func TestOnlyTheServersOwnTextReadsBackAsAKey(t *testing.T) {
	key, id := splitStoredRecord(`{"org":"acme","seat":"3"}`)
	if id != "" || key["org"] != "acme" || key["seat"] != "3" {
		t.Errorf("canonical text read as id=%q key=%v", id, key)
	}
	for _, text := range []string{"p1", `{"seat":"3","org":"acme"}`, `{"org":3}`, `{}`, `[]`, `{"org":"a"} `, ""} {
		if key, id := splitStoredRecord(text); key != nil || id != text {
			t.Errorf("%q read as id=%q key=%v, want it left as an id", text, id, key)
		}
	}
}

func TestPreviewTokenForACompositeRecordCarriesItsKeyAndNoRecordID(t *testing.T) {
	token := mustSign(t, previewClaims{
		Scope:     PreviewScopeRecord,
		Model:     "memberships",
		RecordKey: map[string]string{"org": "acme", "seat": "3"},
		Epoch:     2,
		Expires:   time.Now().Add(time.Hour),
	})

	preview, ok := parse(t, token)["preview"].(map[string]interface{})
	if !ok {
		t.Fatal("no preview claim")
	}
	key, _ := preview["record_key"].(map[string]interface{})
	if len(key) != 2 || key["org"] != "acme" || key["seat"] != "3" {
		t.Errorf("record_key = %v, want every key field as text", preview["record_key"])
	}
	if _, has := preview["record_id"]; has {
		t.Errorf("a composite claim also carried record_id: %v", preview)
	}
	if preview["model"] != "memberships" || preview["scope"] != "record" || preview["epoch"] != float64(2) {
		t.Errorf("claim = %v", preview)
	}
}

func TestAProjectTokenNamesNoRecordKeyEither(t *testing.T) {
	token := mustSign(t, previewClaims{Scope: PreviewScopeProject, RecordKey: map[string]string{"org": "a"}, Epoch: 1, Expires: time.Now().Add(time.Hour)})
	preview, _ := parse(t, token)["preview"].(map[string]interface{})
	if _, has := preview["record_key"]; has {
		t.Errorf("a project claim named a record: %v", preview)
	}
}

func TestALinkIsStoredByItsRecordForm(t *testing.T) {
	if got := (PreviewLink{RecordID: "p1"}).storedRecord(); got != "p1" {
		t.Errorf("stored %q", got)
	}
	if got := (PreviewLink{RecordKey: map[string]string{"seat": "3", "org": "a"}}).storedRecord(); got != `{"org":"a","seat":"3"}` {
		t.Errorf("stored %q", got)
	}
}

func TestAListedLinkNamesItsCompositeRecord(t *testing.T) {
	link := PreviewLink{ID: "pl_x", Scope: "record", Model: "memberships"}
	link.setRecord(`{"org":"acme","seat":"3"}`)
	out, err := json.Marshal(link)
	if err != nil || !strings.Contains(string(out), `"recordKey":{"org":"acme","seat":"3"}`) || strings.Contains(string(out), "recordId") {
		t.Errorf("link = %s, %v", out, err)
	}
	one := PreviewLink{ID: "pl_y", Scope: "record", Model: "posts"}
	one.setRecord("p1")
	out, _ = json.Marshal(one)
	if !strings.Contains(string(out), `"recordId":"p1"`) || strings.Contains(string(out), "recordKey") {
		t.Errorf("a one-field link changed shape: %s", out)
	}
}
