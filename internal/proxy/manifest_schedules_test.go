package proxy

import (
	"encoding/json"
	"testing"

	schedspec "github.com/supatype/server/internal/schedules/spec"
)

const schedulesManifest = `{
  "schema": "public",
  "schedules": {
    "poll": {"function": "poll-stock", "timeout": 4000, "every": 900},
    "nightly": {"function": "report", "timeout": 10000, "cron": "0 3 * * *"}
  }
}`

func loadSchedulesManifest(t *testing.T) *RouteManifest {
	t.Helper()
	m, err := ParseRouteManifestJSON([]byte(schedulesManifest))
	if err != nil {
		t.Fatalf("a manifest with schedules failed to load: %v", err)
	}
	return m
}

// The key is read from the JSON `supatype push` writes, and a manifest without it loads as "no jobs",
// writing nothing new back out.
func TestSchedulesLoadFromTheManifest(t *testing.T) {
	m := loadSchedulesManifest(t)
	if got := m.Schedules["poll"]; got.Function != "poll-stock" || got.Every != 900 || got.Timeout != 4000 {
		t.Errorf("poll = %+v", got)
	}
	if got := m.Schedules["nightly"]; got.Cron != "0 3 * * *" {
		t.Errorf("nightly = %+v", got)
	}
	old, err := ParseRouteManifestJSON([]byte(`{"schema":"public"}`))
	if err != nil {
		t.Fatal(err)
	}
	if old.Schedules != nil {
		t.Errorf("a manifest without the key has %+v", old.Schedules)
	}
	out, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(out, &generic); err != nil {
		t.Fatal(err)
	}
	if _, ok := generic["schedules"]; ok {
		t.Error("an empty manifest wrote schedules")
	}
}

func TestCloneRouteManifestCopiesTheSchedules(t *testing.T) {
	m := loadSchedulesManifest(t)
	cp := CloneRouteManifest(m)
	cp.Schedules["poll"] = schedspec.Schedule{Function: "changed"}
	delete(cp.Schedules, "nightly")
	if m.Schedules["poll"].Function != "poll-stock" {
		t.Error("a change to the clone reached the original")
	}
	if _, ok := m.Schedules["nightly"]; !ok {
		t.Error("deleting from the clone deleted from the original")
	}
}

func TestMergeReplacesTheSchedulesWholesale(t *testing.T) {
	base := loadSchedulesManifest(t)
	MergeRouteManifest(base, &RouteManifest{Schedules: map[string]schedspec.Schedule{"other": {Function: "o", Every: 60}}})
	if _, kept := base.Schedules["poll"]; kept || base.Schedules["other"].Function != "o" {
		t.Errorf("schedules were merged key by key: %+v", base.Schedules)
	}
}

func TestMergeWithAnEmptyOverlayClearsTheSchedulesAndWithNoneLeavesThem(t *testing.T) {
	base := loadSchedulesManifest(t)
	MergeRouteManifest(base, &RouteManifest{})
	if len(base.Schedules) != 2 {
		t.Errorf("an overlay that says nothing about schedules changed them: %+v", base.Schedules)
	}
	MergeRouteManifest(base, &RouteManifest{Schedules: map[string]schedspec.Schedule{}})
	if len(base.Schedules) != 0 {
		t.Errorf("an empty overlay map did not clear the schedules: %+v", base.Schedules)
	}
}

func TestMergeCopiesTheOverlaysSchedulesRatherThanSharingThem(t *testing.T) {
	overlay := loadSchedulesManifest(t)
	base := &RouteManifest{}
	MergeRouteManifest(base, overlay)
	base.Schedules["poll"] = schedspec.Schedule{Function: "changed"}
	if overlay.Schedules["poll"].Function != "poll-stock" {
		t.Error("the merged manifest shares memory with the overlay")
	}
}
