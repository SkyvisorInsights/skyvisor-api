package config

import (
	"testing"
	"time"
)

// chainOf renders the resolved chain as "provider:model" strings so tests can
// assert order and membership in one comparison.
func chainOf(cfg Config) []string {
	out := make([]string, 0, len(cfg.AssistantChain))
	for _, entry := range cfg.AssistantChain {
		out = append(out, entry.Provider+":"+entry.Model)
	}
	return out
}

func resolve(t *testing.T, env map[string]string) Config {
	t.Helper()
	for key, val := range env {
		t.Setenv(key, val)
	}
	var cfg Config
	cfg.GoogleAPIKey = env["GOOGLE_API_KEY"]
	cfg.GenAIModel = "gemini-2.5-flash"
	if err := resolveAssistant(&cfg); err != nil {
		t.Fatalf("resolveAssistant() error = %v", err)
	}
	return cfg
}

func equal(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestResolveAssistantSynthesizesFreeTail(t *testing.T) {
	cfg := resolve(t, map[string]string{
		"ASSISTANT_PROVIDER":               "gemini",
		"GOOGLE_API_KEY":                   "google-key",
		"LLM_PROVIDER_OPEN_ROUTER_API_KEY": "shared-key",
	})

	want := []string{
		"gemini:gemini-2.5-flash",
		"openrouter-free:z-ai/glm-5.2:free",
		"openrouter-free:nvidia/nemotron-3-super-120b-a12b:free",
	}
	if got := chainOf(cfg); !equal(got, want) {
		t.Fatalf("chain = %v, want %v", got, want)
	}
	if cfg.AssistantProvider != "gemini" || cfg.AssistantModel != "gemini-2.5-flash" {
		t.Fatalf("head = %s/%s", cfg.AssistantProvider, cfg.AssistantModel)
	}
}

func TestResolveAssistantNoKeysAtAllStillHasFreeTail(t *testing.T) {
	// The point of the whole feature: a checkout with no personal keys still
	// answers, using the platform-owned fallback credential.
	cfg := resolve(t, map[string]string{
		"LLM_PROVIDER_OPEN_ROUTER_API_KEY": "shared-key",
	})

	want := []string{
		"openrouter-free:z-ai/glm-5.2:free",
		"openrouter-free:nvidia/nemotron-3-super-120b-a12b:free",
	}
	if got := chainOf(cfg); !equal(got, want) {
		t.Fatalf("chain = %v, want %v", got, want)
	}
	for _, entry := range cfg.AssistantChain {
		if !entry.Free {
			t.Fatalf("entry %s is not marked free", entry.Model)
		}
	}
}

func TestResolveAssistantNoCredentialsIsEmptyNotFatal(t *testing.T) {
	cfg := resolve(t, map[string]string{})
	if len(cfg.AssistantChain) != 0 {
		t.Fatalf("chain = %v, want empty", chainOf(cfg))
	}
	if len(cfg.AssistantSkipped) == 0 {
		t.Fatal("AssistantSkipped is empty; startup could not explain the missing providers")
	}
}

func TestResolveAssistantSkipsEntryWithoutCredential(t *testing.T) {
	// gemini has no key here, so it drops out rather than taking the process
	// down or occupying the head of the chain.
	cfg := resolve(t, map[string]string{
		"ASSISTANT_CHAIN":                  "gemini:gemini-2.5-flash,openrouter-free:z-ai/glm-5.2:free",
		"LLM_PROVIDER_OPEN_ROUTER_API_KEY": "shared-key",
	})

	want := []string{"openrouter-free:z-ai/glm-5.2:free"}
	if got := chainOf(cfg); !equal(got, want) {
		t.Fatalf("chain = %v, want %v", got, want)
	}
	if len(cfg.AssistantSkipped) != 1 || cfg.AssistantSkipped[0] != "gemini:gemini-2.5-flash" {
		t.Fatalf("skipped = %v", cfg.AssistantSkipped)
	}
}

func TestResolveAssistantParsesModelIDsContainingColons(t *testing.T) {
	cfg := resolve(t, map[string]string{
		"ASSISTANT_CHAIN":                  "openrouter-free:z-ai/glm-5.2:free",
		"LLM_PROVIDER_OPEN_ROUTER_API_KEY": "shared-key",
	})
	if len(cfg.AssistantChain) != 1 {
		t.Fatalf("chain = %v", chainOf(cfg))
	}
	if cfg.AssistantChain[0].Model != "z-ai/glm-5.2:free" {
		t.Fatalf("model = %q; only the first colon separates provider from model", cfg.AssistantChain[0].Model)
	}
}

func TestResolveAssistantExplicitChainGetsNoFreeTail(t *testing.T) {
	cfg := resolve(t, map[string]string{
		"ASSISTANT_CHAIN":                  "openrouter:deepseek/deepseek-v4-flash",
		"OPENROUTER_API_KEY":               "personal-key",
		"LLM_PROVIDER_OPEN_ROUTER_API_KEY": "shared-key",
	})
	want := []string{"openrouter:deepseek/deepseek-v4-flash"}
	if got := chainOf(cfg); !equal(got, want) {
		t.Fatalf("chain = %v, want %v; an explicit chain is authoritative", got, want)
	}
}

func TestResolveAssistantFallbackKeyFallsBackToPersonalKey(t *testing.T) {
	cfg := resolve(t, map[string]string{
		"ASSISTANT_CHAIN":    "openrouter-free:z-ai/glm-5.2:free",
		"OPENROUTER_API_KEY": "personal-key",
	})
	if len(cfg.AssistantChain) != 1 || cfg.AssistantChain[0].APIKey != "personal-key" {
		t.Fatalf("chain = %#v; a developer with only OPENROUTER_API_KEY should still get the free tail", cfg.AssistantChain)
	}
}

func TestResolveAssistantDisableFreeFallback(t *testing.T) {
	cfg := resolve(t, map[string]string{
		"ASSISTANT_PROVIDER":               "openrouter",
		"OPENROUTER_API_KEY":               "personal-key",
		"LLM_PROVIDER_OPEN_ROUTER_API_KEY": "shared-key",
		"ASSISTANT_DISABLE_FREE_FALLBACK":  "true",
	})
	want := []string{"openrouter:google/gemini-2.5-flash"}
	if got := chainOf(cfg); !equal(got, want) {
		t.Fatalf("chain = %v, want %v", got, want)
	}
}

func TestResolveAssistantDeduplicates(t *testing.T) {
	cfg := resolve(t, map[string]string{
		"ASSISTANT_CHAIN":                  "openrouter-free:z-ai/glm-5.2:free,openrouter-free:z-ai/glm-5.2:free",
		"LLM_PROVIDER_OPEN_ROUTER_API_KEY": "shared-key",
	})
	if len(cfg.AssistantChain) != 1 {
		t.Fatalf("chain = %v, want the duplicate collapsed", chainOf(cfg))
	}
}

func TestResolveAssistantRejectsUnknownProvider(t *testing.T) {
	t.Setenv("ASSISTANT_CHAIN", "hermes:some/model")
	var cfg Config
	if err := resolveAssistant(&cfg); err == nil {
		t.Fatal("resolveAssistant() expected an error for an unknown provider")
	}
}

func TestResolveAssistantRejectsMalformedEntry(t *testing.T) {
	t.Setenv("ASSISTANT_CHAIN", "openrouter")
	var cfg Config
	if err := resolveAssistant(&cfg); err == nil {
		t.Fatal("resolveAssistant() expected an error for a provider with no model")
	}
}

func TestResolveAssistantDefaults(t *testing.T) {
	cfg := resolve(t, map[string]string{"LLM_PROVIDER_OPEN_ROUTER_API_KEY": "shared-key"})
	if cfg.AssistantCooldown != 5*time.Minute {
		t.Fatalf("cooldown = %v, want 5m", cfg.AssistantCooldown)
	}
	if !cfg.AssistantFreePlanUsesFree {
		t.Fatal("AssistantFreePlanUsesFree = false, want true by default")
	}
	if cfg.OpenRouterBaseURL != "https://openrouter.ai/api/v1" {
		t.Fatalf("base URL = %q", cfg.OpenRouterBaseURL)
	}
}

func TestResolveAssistantRejectsBadCooldown(t *testing.T) {
	t.Setenv("ASSISTANT_ENTRY_COOLDOWN", "soon")
	var cfg Config
	if err := resolveAssistant(&cfg); err == nil {
		t.Fatal("resolveAssistant() expected an error for a non-duration cooldown")
	}
}

func TestResolveAssistantAcceptsFallbackKeyAliases(t *testing.T) {
	// The estate spells the platform key several ways. Each alias must still
	// light up the free tail, and the canonical name must win when they clash.
	for _, alias := range []string{
		"LLM_PROVIDER_OPEN_ROUTER_API_KEY",
		"LLM_PROVIDER_OPENROUTER_APIKEY",
		"OPENROUTER_FALLBACK_API_KEY",
	} {
		t.Run(alias, func(t *testing.T) {
			cfg := resolve(t, map[string]string{
				"ASSISTANT_CHAIN": "openrouter-free:z-ai/glm-5.2:free",
				alias:             "shared-key",
			})
			if len(cfg.AssistantChain) != 1 || cfg.AssistantChain[0].APIKey != "shared-key" {
				t.Fatalf("%s did not resolve the free tail: %#v", alias, cfg.AssistantChain)
			}
		})
	}
}

func TestResolveAssistantCanonicalKeyWinsOverAliases(t *testing.T) {
	cfg := resolve(t, map[string]string{
		"ASSISTANT_CHAIN":                  "openrouter-free:z-ai/glm-5.2:free",
		"LLM_PROVIDER_OPEN_ROUTER_API_KEY": "canonical",
		"OPENROUTER_FALLBACK_API_KEY":      "alias",
	})
	if cfg.AssistantChain[0].APIKey != "canonical" {
		t.Fatalf("APIKey = %q, want the canonical spelling to win", cfg.AssistantChain[0].APIKey)
	}
}
