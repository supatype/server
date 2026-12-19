package proxy

import (
	"encoding/json"
	"testing"
)

const webhooksManifest = `{
  "schema": "public",
  "webhooks": {
    "posts": {
      "postEvents": {
        "model": "Post",
        "events": ["create", "update"],
        "url": "https://example.com/hooks/posts",
        "secret": {"env": "POST_WEBHOOK_SECRET"}
      },
      "envUrl": {
        "model": "Post",
        "events": ["delete"],
        "url": {"env": "POST_WEBHOOK_URL"},
        "secret": {"env": "POST_WEBHOOK_SECRET"}
      }
    }
  }
}`

func TestWebhooksLoadFromTheManifest(t *testing.T) {
	m, err := ParseRouteManifestJSON([]byte(webhooksManifest))
	if err != nil {
		t.Fatalf("the CLI's webhooks manifest must parse: %v", err)
	}
	table, entry, ok := m.WebhookNamed("postEvents")
	if !ok || table != "posts" || entry.Model != "Post" || entry.URL.URL != "https://example.com/hooks/posts" || entry.Secret.Env != "POST_WEBHOOK_SECRET" {
		t.Fatalf("postEvents = %q %+v %v", table, entry, ok)
	}
	if !entry.Fires("insert") || entry.Fires("delete") || entry.Fires("truncate") {
		t.Errorf("Fires on postEvents: %v %v %v", entry.Fires("insert"), entry.Fires("delete"), entry.Fires("truncate"))
	}
	_, envEntry, _ := m.WebhookNamed("envUrl")
	if envEntry.URL.Env != "POST_WEBHOOK_URL" || envEntry.URL.URL != "" {
		t.Errorf("env URL = %+v", envEntry.URL)
	}
	if names := m.Webhooks.Names(); len(names) != 2 || names[0] != "envUrl" || names[1] != "postEvents" {
		t.Errorf("names = %v", names)
	}
	old, err := ParseRouteManifestJSON([]byte(`{"schema":"public"}`))
	if err != nil || old.Webhooks != nil {
		t.Errorf("a manifest without webhooks = %+v, %v", old, err)
	}
}

func TestCloneAndMergeCopyTheWebhooks(t *testing.T) {
	m, err := ParseRouteManifestJSON([]byte(webhooksManifest))
	if err != nil {
		t.Fatal(err)
	}
	cp := CloneRouteManifest(m)
	changed := cp.Webhooks["posts"]["postEvents"]
	changed.Model = "Changed"
	changed.Events[0] = "delete"
	cp.Webhooks["posts"]["postEvents"] = changed
	if m.Webhooks["posts"]["postEvents"].Model != "Post" || m.Webhooks["posts"]["postEvents"].Events[0] != "create" {
		t.Error("a change to the clone reached the original")
	}
	MergeRouteManifest(m, &RouteManifest{Webhooks: Webhooks{"orders": {"orderEvents": {Model: "Order", Events: []string{"create"}}}}})
	if _, kept := m.Webhooks["posts"]; kept || m.Webhooks["orders"]["orderEvents"].Model != "Order" {
		t.Errorf("webhooks were not replaced wholesale: %+v", m.Webhooks)
	}
	MergeRouteManifest(m, &RouteManifest{})
	if len(m.Webhooks) != 1 {
		t.Errorf("an overlay without webhooks changed them: %+v", m.Webhooks)
	}
	out, err := json.Marshal(&RouteManifest{})
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(out, &generic); err != nil {
		t.Fatal(err)
	}
	if _, ok := generic["webhooks"]; ok {
		t.Error("an empty manifest wrote webhooks")
	}
}

func TestWebhookURLMarshalsLiteralAndEnvForms(t *testing.T) {
	literal, err := json.Marshal(WebhookURL{URL: "https://example.com/hook"})
	if err != nil || string(literal) != `"https://example.com/hook"` {
		t.Errorf("literal URL marshaled as %s (%v)", literal, err)
	}
	fromEnv, err := json.Marshal(WebhookURL{Env: "HOOK_URL"})
	if err != nil || string(fromEnv) != `{"env":"HOOK_URL"}` {
		t.Errorf("env URL marshaled as %s (%v)", fromEnv, err)
	}
}

func TestWebhookURLUnmarshalRejectsMalformedAndEmptyForms(t *testing.T) {
	var u WebhookURL
	if err := u.UnmarshalJSON([]byte(`"bad\q"`)); err == nil {
		t.Error("an invalid JSON string must be refused")
	}
	for _, raw := range []string{`{}`, `{"env":""}`, `{"unknown":"x"}`, `not-json`} {
		if err := u.UnmarshalJSON([]byte(raw)); err == nil {
			t.Errorf("UnmarshalJSON(%s) succeeded, want an error", raw)
		}
	}
	if err := u.UnmarshalJSON([]byte(`{"env":"HOOK_URL"}`)); err != nil || u.Env != "HOOK_URL" || u.URL != "" {
		t.Errorf("env form = %+v, %v", u, err)
	}
}

func TestWebhookLookupsAnswerWhenAbsent(t *testing.T) {
	w := Webhooks{"posts": {"postEvents": {Model: "Post"}}}
	if _, _, ok := w.Webhook("missing"); ok {
		t.Error("Webhook found a name that is not declared")
	}
	var nilManifest *RouteManifest
	if _, _, ok := nilManifest.WebhookNamed("postEvents"); ok {
		t.Error("a nil manifest must not report a webhook")
	}
	m := &RouteManifest{Webhooks: w}
	if _, _, ok := m.WebhookNamed("missing"); ok {
		t.Error("WebhookNamed found a name that is not declared")
	}
}
