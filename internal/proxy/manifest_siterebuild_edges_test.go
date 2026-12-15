package proxy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestASiteSelectorWithNoNamesWritesAnEmptyListAndATruncatedWordIsRefused(t *testing.T) {
	raw, err := json.Marshal(SiteSelector{})
	if err != nil || string(raw) != "[]" {
		t.Errorf("marshal = %s %v", raw, err)
	}
	var s SiteSelector
	if err := s.UnmarshalJSON([]byte(`"all`)); err == nil {
		t.Error(`a string that is cut short must be refused, not read as "all"`)
	}
}

func TestATargetThatIsNotAnObjectIsRefusedAndTheErrorNamesNoValue(t *testing.T) {
	var target SiteRebuildTarget
	err := json.Unmarshal([]byte(`{"kind": 5}`), &target)
	if err == nil {
		t.Fatal("a kind that is not a string must be refused")
	}
	if err := target.UnmarshalJSON([]byte(`[1]`)); err == nil {
		t.Error("a target that is not an object must be refused")
	}
	if err := target.UnmarshalJSON([]byte(`{"kind":"webhook","url":{"env":"X","extra":"hook-secret"}}`)); err == nil || strings.Contains(err.Error(), "hook-secret") {
		t.Errorf("an env reference with another key must be refused without quoting it: %v", err)
	}
}

func TestCloningATargetCopiesItsSecretNameToo(t *testing.T) {
	m := &RouteManifest{SiteRebuildTarget: &SiteRebuildTarget{
		Kind: SiteRebuildWebhook, URL: "https://example.com/hook", Secret: &EnvRef{Env: "HOOK"}, Token: &EnvRef{Env: "TOK"},
	}}
	c := CloneRouteManifest(m)
	c.SiteRebuildTarget.Secret.Env = "OTHER"
	c.SiteRebuildTarget.Token.Env = "OTHER"
	if m.SiteRebuildTarget.Secret.Env != "HOOK" || m.SiteRebuildTarget.Token.Env != "TOK" {
		t.Errorf("writing the clone reached the original: %+v", m.SiteRebuildTarget)
	}
}

func TestAnOverlayTargetReplacesTheBasesAndNoneLeavesItAlone(t *testing.T) {
	base := &RouteManifest{SiteRebuildTarget: &SiteRebuildTarget{Kind: SiteRebuildGitHub, Repo: "acme/site"}}
	MergeRouteManifest(base, &RouteManifest{})
	if base.SiteRebuildTarget == nil || base.SiteRebuildTarget.Repo != "acme/site" {
		t.Fatalf("an overlay with no target changed the base: %+v", base.SiteRebuildTarget)
	}
	overlay := &RouteManifest{SiteRebuildTarget: &SiteRebuildTarget{Kind: SiteRebuildWebhook, URL: "https://example.com/hook"}}
	MergeRouteManifest(base, overlay)
	if base.SiteRebuildTarget.Kind != SiteRebuildWebhook || base.SiteRebuildTarget.Repo != "" {
		t.Errorf("the overlay's target must replace the base's whole: %+v", base.SiteRebuildTarget)
	}
	overlay.SiteRebuildTarget.URL = "https://changed"
	if base.SiteRebuildTarget.URL != "https://example.com/hook" {
		t.Error("the merged target must be a copy of the overlay's")
	}
}

func TestAWebhookURLIsTheLiteralOneOrWhatTheVariableHoldsNow(t *testing.T) {
	read := func(name string) (string, bool) { return "https://hook.example/" + name, name == "SET" }
	if got, err := (&SiteRebuildTarget{URL: "https://literal"}).WebhookURL(read); err != nil || got != "https://literal" {
		t.Errorf("literal: %q %v", got, err)
	}
	if got, err := (&SiteRebuildTarget{URLEnv: &EnvRef{Env: "SET"}}).WebhookURL(read); err != nil || got != "https://hook.example/SET" {
		t.Errorf("set: %q %v", got, err)
	}
	got, err := (&SiteRebuildTarget{URLEnv: &EnvRef{Env: "UNSET"}}).WebhookURL(read)
	if err == nil || got != "" || !strings.Contains(err.Error(), "UNSET") || strings.Contains(err.Error(), "hook.example") {
		t.Errorf("unset: %q %v", got, err)
	}
}

func TestFunctionLimitsAreZeroWhenAbsentAndMillisecondsWhenSet(t *testing.T) {
	var none *RouteLimits
	if none.FunctionsTimeout() != 0 || none.FunctionsFirstByte() != 0 || (&RouteLimits{FunctionsTimeoutMS: -1, FunctionsFirstByteMS: -1}).FunctionsTimeout() != 0 {
		t.Error("no limit must read as zero")
	}
	l := &RouteLimits{FunctionsTimeoutMS: 1500, FunctionsFirstByteMS: 250}
	if l.FunctionsTimeout() != 1500*time.Millisecond || l.FunctionsFirstByte() != 250*time.Millisecond {
		t.Errorf("limits = %v %v", l.FunctionsTimeout(), l.FunctionsFirstByte())
	}
}
