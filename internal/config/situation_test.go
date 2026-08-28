package config

import (
	"testing"
	"time"
)

func TestSituationDefaultsAreOffAndSafe(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("OIDC_ISSUER_URL", "https://issuer.example.com/")
	t.Setenv("OIDC_AUDIENCE", "skyvisor")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// The poller is an always-on workload against a dozen third parties. It
	// stays off until switched on deliberately.
	if cfg.SituationEnabled {
		t.Error("SituationEnabled defaults to true")
	}
	if cfg.SituationPollTick != 15*time.Second {
		t.Errorf("SituationPollTick = %s", cfg.SituationPollTick)
	}
	if cfg.SituationRetention != 720*time.Hour {
		t.Errorf("SituationRetention = %s", cfg.SituationRetention)
	}
	// USGS, EMSC, GDACS and OurAirports throttle or block a default Go user
	// agent, so this must never be empty.
	if cfg.SituationUserAgent == "" {
		t.Error("SituationUserAgent is empty")
	}
}

func TestSituationEnabledIsTruthy(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("OIDC_ISSUER_URL", "https://issuer.example.com/")
	t.Setenv("OIDC_AUDIENCE", "skyvisor")
	t.Setenv("SITUATION_ENABLED", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.SituationEnabled {
		t.Error("SituationEnabled = false with SITUATION_ENABLED=true")
	}
}

func TestSituationRejectsAnUnparseableDuration(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("OIDC_ISSUER_URL", "https://issuer.example.com/")
	t.Setenv("OIDC_AUDIENCE", "skyvisor")
	t.Setenv("SITUATION_POLL_TICK", "every-so-often")

	// Silently falling back to the default would leave an operator believing
	// they had changed the cadence.
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted an unparseable SITUATION_POLL_TICK")
	}
}

func TestSituationDisabledLayersAreParsedAsAList(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("OIDC_ISSUER_URL", "https://issuer.example.com/")
	t.Setenv("OIDC_AUDIENCE", "skyvisor")
	t.Setenv("SITUATION_DISABLED_LAYERS", " sigmet.intl , fire.firms ")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.SituationDisabledLayers) != 2 {
		t.Fatalf("got %d disabled layers, want 2", len(cfg.SituationDisabledLayers))
	}
	// Operators paste these from a dashboard, so surrounding spaces must not
	// turn into a layer ID that matches nothing.
	if cfg.SituationDisabledLayers[0] != "sigmet.intl" || cfg.SituationDisabledLayers[1] != "fire.firms" {
		t.Errorf("disabled layers = %#v", cfg.SituationDisabledLayers)
	}
}
