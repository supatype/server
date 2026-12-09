package modelhooks

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const (
	memberKey     = `{"model_table":"memberships","record_key":{"org":"acme","seat":3}}`
	unreadablePre = "Could not read the publish arguments: "
	unchecked     = "The record's key could not be checked against this table's hooks, so the publish was not applied"
)

func memberHooks() map[string]TableHooksView {
	return map[string]TableHooksView{"memberships": {EventBeforeChange: HookConfigEntry{Function: "moderate"}}}
}

// filterOf is the filter a hook was told its record is named by, decoded.
func filterOf(t *testing.T, payload map[string]json.RawMessage) string {
	t.Helper()
	var f string
	if err := json.Unmarshal(payload["filter"], &f); err != nil {
		t.Fatalf("filter %s: %v", payload["filter"], err)
	}
	return f
}

func keyedBy(cols ...string) PrimaryKeyFunc {
	return func(*http.Request, string) []string { return cols }
}

func shapesOf(keys map[string][]string) ShapeFunc {
	return func(table string) (TableShape, bool) {
		k, ok := keys[table]
		return TableShape{PrimaryKey: k}, ok
	}
}

func TestPublishWithARecordKeyRunsTheHookOnTheCompositeDraft(t *testing.T) {
	cb := NewCallback(CallbackOptions{PrimaryKey: keyedBy("org", "seat")})
	s := newPublishStack(t, publishOpts{hooks: memberHooks(), callback: cb})

	status, body := s.publish(t, "/rpc/publish", "supatype", memberKey)

	if status != http.StatusOK {
		t.Fatalf("status = %d %q, want the publish let through", status, body)
	}
	if want := (RecordRef{Key: map[string]string{"org": "acme", "seat": "3"}}); !reflect.DeepEqual(s.drafts.ref, want) {
		t.Fatalf("draft read for %+v, want %+v", s.drafts.ref, want)
	}
	events, payloads := s.hooks()
	if len(events) != 1 || events[0] != EventBeforeChange {
		t.Fatalf("events = %v, want one beforeChange", events)
	}
	if filterOf(t, payloads[0]) != "org=eq.acme&seat=eq.3" {
		t.Fatalf("filter = %s, want every key column", filterOf(t, payloads[0]))
	}
	if len(payloads[0]["previousPath"]) == 0 {
		t.Fatal("no previous() path for a record named by its whole key")
	}
}

func TestPublishWithARecordKeyReadsTheShapeFromTheManifest(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: memberHooks(), shapes: shapesOf(map[string][]string{"memberships": {"org", "seat"}})})

	status, body := s.publish(t, "/rpc/publish", "supatype", memberKey)

	if status != http.StatusOK {
		t.Fatalf("status = %d %q", status, body)
	}
	_, payloads := s.hooks()
	if filterOf(t, payloads[0]) != "org=eq.acme&seat=eq.3" {
		t.Fatalf("filter = %s", filterOf(t, payloads[0]))
	}
}

func TestUnpublishAndScheduleTakeARecordKeyToo(t *testing.T) {
	for _, path := range []string{"/rpc/unpublish", "/rpc/schedule_publish"} {
		t.Run(path, func(t *testing.T) {
			cb := NewCallback(CallbackOptions{PrimaryKey: keyedBy("org", "seat")})
			s := newPublishStack(t, publishOpts{hooks: memberHooks(), callback: cb})
			body := `{"model_table":"memberships","record_key":{"org":"acme","seat":"3"},"locales":["fr"],"at":"2027-01-01T09:00:00Z"}`
			if status, msg := s.publish(t, path, "supatype", body); status != http.StatusOK {
				t.Fatalf("status = %d %q", status, msg)
			}
		})
	}
}

func TestPublishRefusesARecordKeyItCannotCheck(t *testing.T) {
	known := shapesOf(map[string][]string{"memberships": {"org", "seat"}, "posts": {"id"}})
	cases := []struct {
		name  string
		opts  publishOpts
		table string
		body  string
		code  int
		want  string
	}{
		{"neither", publishOpts{}, "memberships", `{"model_table":"memberships"}`, 400, unreadablePre + "record_id or record_key is missing"},
		{"both", publishOpts{}, "memberships", `{"model_table":"memberships","record_id":"x","record_key":{"org":"a","seat":1}}`, 400, unreadablePre + "send record_id or record_key, not both"},
		{"a null record_id beside a key", publishOpts{}, "memberships", `{"model_table":"memberships","record_id":null,"record_key":{"org":"a","seat":1}}`, 400, "not both"},
		{"a string key", publishOpts{}, "memberships", `{"model_table":"memberships","record_key":"acme"}`, 400, unreadablePre + "record_key must be a JSON object"},
		{"a null key", publishOpts{}, "memberships", `{"model_table":"memberships","record_key":null}`, 400, "record_key must be a JSON object"},
		{"an array key", publishOpts{}, "memberships", `{"model_table":"memberships","record_key":["acme",3]}`, 400, "record_key must be a JSON object"},
		{"a boolean part", publishOpts{}, "memberships", `{"model_table":"memberships","record_key":{"org":"a","seat":true}}`, 400, unreadablePre + "record_key.seat must be a string or a number"},
		{"an object part", publishOpts{}, "memberships", `{"model_table":"memberships","record_key":{"org":"a","seat":{"n":1}}}`, 400, "record_key.seat must be a string or a number"},
		{"an empty key", publishOpts{}, "memberships", `{"model_table":"memberships","record_key":{}}`, 400, "record_key must be a JSON object"},
		{"a blank part", publishOpts{}, "memberships", `{"model_table":"memberships","record_key":{"org":"a","seat":" "}}`, 400, "record_key.seat must be a string or a number"},
		{"an empty part", publishOpts{}, "memberships", `{"model_table":"memberships","record_key":{"org":"a","seat":""}}`, 400, "record_key.seat must be a string or a number"},
		{"a null part", publishOpts{}, "memberships", `{"model_table":"memberships","record_key":{"org":"a","seat":null}}`, 400, "record_key.seat must be a string or a number"},
		{"a partial key", publishOpts{shapes: known}, "memberships", `{"model_table":"memberships","record_key":{"org":"a"}}`, 400,
			unreadablePre + "record_key must name every key field of memberships (org, seat) and nothing else"},
		{"an extra part", publishOpts{shapes: known}, "memberships", `{"model_table":"memberships","record_key":{"org":"a","seat":1,"foo":2}}`, 400,
			"record_key must name every key field of memberships (org, seat) and nothing else"},
		{"a wrong part", publishOpts{shapes: known}, "memberships", `{"model_table":"memberships","record_key":{"org":"a","team":1}}`, 400, "and nothing else"},
		{"record_id on a composite model", publishOpts{shapes: known}, "memberships", `{"model_table":"memberships","record_id":"a"}`, 400,
			unreadablePre + "memberships is keyed on org and seat: send record_key, not record_id"},
		{"record_key on a one-field model", publishOpts{shapes: known, hooks: beforeHooks("m")}, "posts", `{"model_table":"posts","record_key":{"id":"p1"}}`, 400,
			unreadablePre + "posts is keyed on one field (id): send record_id, not record_key"},
		{"a key whose shape is unknown", publishOpts{}, "memberships", memberKey, 503, unchecked},
		{"a key the callback cannot name", publishOpts{callback: NewCallback(CallbackOptions{})}, "memberships", memberKey, 503, unchecked},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.opts.hooks == nil {
				tc.opts.hooks = memberHooks()
			}
			s := newPublishStack(t, tc.opts)
			status, body := s.publish(t, "/rpc/publish", "supatype", tc.body)
			if status != tc.code || !strings.Contains(body, tc.want) {
				t.Fatalf("got %d %q, want %d containing %q", status, body, tc.code, tc.want)
			}
			if calls, _ := s.upstream(); calls != 0 {
				t.Fatal("a call the hooks could not check still reached the database")
			}
			if s.drafts.called() != 0 {
				t.Fatal("a draft was read for a key that was not checked")
			}
		})
	}
}

func TestAKeyOfThreeFieldsIsNamedInFull(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: memberHooks(), shapes: shapesOf(map[string][]string{"memberships": {"a", "b", "c"}})})
	_, body := s.publish(t, "/rpc/publish", "supatype", `{"model_table":"memberships","record_id":"x"}`)
	if !strings.Contains(body, "memberships is keyed on a, b and c: send record_key, not record_id") {
		t.Fatalf("body = %q", body)
	}
}

func TestACompositeSaveDraftsThatPublishesIsStillRefused(t *testing.T) {
	body := `{"model_table":"memberships","record_ids":[{"org":"acme","seat":3}],"data":{"role":"x"},"publish":true}`
	s := newPublishStack(t, publishOpts{hooks: memberHooks()})

	status, msg := s.publish(t, savePath, "supatype", body)

	if status != http.StatusUnprocessableEntity || !strings.Contains(msg, "publish it separately") {
		t.Fatalf("got %d %q, want the 422 refusal", status, msg)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("a composite save-and-publish reached the database")
	}
}

func TestPublishFilterNamesEveryKeyColumnOrNothing(t *testing.T) {
	columns := []string{"org", "seat"}
	key := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for name, tc := range map[string]struct {
		key  map[string]string
		want string
	}{
		"the whole key":      {key("org", "a b", "seat", "3"), "org=eq.a+b&seat=eq.3"},
		"a missing column":   {key("org", "a"), ""},
		"an unknown column":  {key("org", "a", "team", "3"), ""},
		"an extra column":    {key("org", "a", "seat", "3", "team", "1"), ""},
		"a different column": {key("org", "a", "team", "3"), ""},
	} {
		if got := publishFilter(columns, publishArgs{table: "memberships", recordKey: tc.key}); got != tc.want {
			t.Errorf("%s: publishFilter = %q, want %q", name, got, tc.want)
		}
	}
	if got := publishFilter(nil, publishArgs{table: "other", recordKey: key("org", "a")}); got != "" {
		t.Errorf("an unknown table: publishFilter = %q, want none", got)
	}
}
