package config

import (
	"testing"
	"time"
)

// The retention windows default to what the contract says: handled events 7 days, events that gave
// up 30, and the constants a zero-value Config falls back to agree with the tags Load applies.
func TestIntegrationsRetentionDefaults(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IntegrationsEventRetention != DefaultIntegrationsEventRetention || DefaultIntegrationsEventRetention != 168*time.Hour {
		t.Errorf("event retention = %v, constant %v", cfg.IntegrationsEventRetention, DefaultIntegrationsEventRetention)
	}
	if cfg.IntegrationsFailedEventRetention != DefaultIntegrationsFailedEventRetention || DefaultIntegrationsFailedEventRetention != 720*time.Hour {
		t.Errorf("failed event retention = %v, constant %v", cfg.IntegrationsFailedEventRetention, DefaultIntegrationsFailedEventRetention)
	}
}

func TestIntegrationsRetentionIsReadFromTheEnvironment(t *testing.T) {
	t.Setenv("SUPATYPE_INTEGRATIONS_EVENT_RETENTION", "24h")
	t.Setenv("SUPATYPE_INTEGRATIONS_FAILED_EVENT_RETENTION", "48h30m")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IntegrationsEventRetention != 24*time.Hour || cfg.IntegrationsFailedEventRetention != 48*time.Hour+30*time.Minute {
		t.Errorf("got %v and %v", cfg.IntegrationsEventRetention, cfg.IntegrationsFailedEventRetention)
	}
}

func TestIntegrationsRetentionRefusesAnUnreadableDuration(t *testing.T) {
	t.Setenv("SUPATYPE_INTEGRATIONS_EVENT_RETENTION", "a week")
	if _, err := Load(); err == nil {
		t.Error("an unreadable retention was accepted")
	}
}

func TestTheAddressGuardIsOnUnlessTheSettingTurnsItOff(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IntegrationsAllowPrivateAddresses {
		t.Error("the guard is off by default")
	}
	t.Setenv("SUPATYPE_INTEGRATIONS_ALLOW_PRIVATE_ADDRESSES", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IntegrationsAllowPrivateAddresses {
		t.Error("the setting was not read")
	}
}
