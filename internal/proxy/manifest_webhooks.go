package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
)

// Webhooks maps table name, then webhook name, to the declaration `supatype push` wrote from a
// model's `webhooks` block. A webhook name is unique across the project, so a lookup by name finds
// one declaration and its table.
type Webhooks map[string]map[string]ModelWebhook

// ModelWebhook is one schema-declared webhook: the events that fire it, its target URL (or the
// variable holding it) and the variable holding its Standard Webhooks signing secret.
type ModelWebhook struct {
	Model  string     `json:"model"`
	Events []string   `json:"events"`
	URL    WebhookURL `json:"url"`
	Secret EnvRef     `json:"secret"`
}

// WebhookURL is a literal https URL or an environment variable name. Only names travel here; values
// are read when a delivery is sent.
type WebhookURL struct {
	URL string
	Env string
}

func (u WebhookURL) MarshalJSON() ([]byte, error) {
	if u.Env != "" {
		return json.Marshal(EnvRef{Env: u.Env})
	}
	return json.Marshal(u.URL)
}

func (u *WebhookURL) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '"' {
		var raw string
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		*u = WebhookURL{URL: raw}
		return nil
	}
	var ref EnvRef
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ref); err != nil || ref.Env == "" {
		return errors.New("a webhook url must be a string or { \"env\": NAME }")
	}
	*u = WebhookURL{Env: ref.Env}
	return nil
}

// CloneWebhooks copies the declaration map so one manifest reload cannot change another's.
func CloneWebhooks(in Webhooks) Webhooks {
	if len(in) == 0 {
		return nil
	}
	out := make(Webhooks, len(in))
	for table, entries := range in {
		copied := make(map[string]ModelWebhook, len(entries))
		for name, entry := range entries {
			entry.Events = slices.Clone(entry.Events)
			copied[name] = entry
		}
		out[table] = copied
	}
	return out
}

// mergeWebhooks replaces the map wholesale, as schedules does. Nil leaves it alone; an empty map
// clears it.
func mergeWebhooks(base, overlay *RouteManifest) {
	if overlay.Webhooks != nil {
		base.Webhooks = CloneWebhooks(overlay.Webhooks)
	}
}

// Webhook finds one declaration by its globally unique name.
func (w Webhooks) Webhook(name string) (table string, entry ModelWebhook, ok bool) {
	for tableName, entries := range w {
		if found, present := entries[name]; present {
			return tableName, found, true
		}
	}
	return "", ModelWebhook{}, false
}

// WebhookNamed is the manifest's declaration for name.
func (m *RouteManifest) WebhookNamed(name string) (string, ModelWebhook, bool) {
	if m == nil {
		return "", ModelWebhook{}, false
	}
	return m.Webhooks.Webhook(name)
}

// WebhookNames lists every declared webhook name in a stable order.
func (w Webhooks) Names() []string {
	var names []string
	for _, entries := range w {
		for name := range entries {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// Fires reports whether this declaration listens for an operation (insert, update or delete).
func (w ModelWebhook) Fires(operation string) bool {
	event := map[string]string{"insert": "create", "update": "update", "delete": "delete"}[operation]
	if event == "" {
		return false
	}
	return slices.Contains(w.Events, event)
}
