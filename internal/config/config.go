package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
)

type Config struct {
	Address     string
	DatabaseURL string
	// AutoMigrate runs golang-migrate on API process start when true.
	// Default false: production uses the Helm migrate Job; set true locally.
	AutoMigrate   bool
	OIDCIssuerURL string
	OIDCAudience  string

	// PublicBaseURL is this API's externally reachable origin. It is the
	// issuer in the OAuth authorization server metadata and the prefix of
	// every endpoint advertised there, so it must match what MCP clients
	// actually dial or discovery fails.
	PublicBaseURL string
	// WebBaseURL is the web app's origin. OAuth authorization redirects the
	// browser there for consent: the API is a JWT resource server with no
	// session of its own, so the web app, which is already the OIDC client,
	// is the only place that knows who is signed in.
	WebBaseURL        string
	AviationstackKey  string
	GoogleAPIKey      string
	GenAIModel        string
	AssistantProvider string // head of the chain, or "" when no provider resolved
	AssistantModel    string
	OpenRouterAPIKey  string
	// OpenRouterFallbackKey is the platform-owned key funding the free lane.
	// Canonical name is LLM_PROVIDER_OPEN_ROUTER_API_KEY, matching the
	// LuminaVault estate; older spellings are accepted as aliases.
	OpenRouterFallbackKey string
	OpenRouterBaseURL     string
	// AssistantChain is the ordered provider list. Entry 0 is tried first;
	// later entries cover credit exhaustion, rate limits, and outages.
	AssistantChain []AssistantEntry
	// AssistantSkipped names chain entries dropped for want of a credential,
	// so startup can say why a configured provider is not in the chain.
	AssistantSkipped          []string
	AssistantCooldown         time.Duration
	AssistantFreePlanUsesFree bool
	// Situation controls the global situational-awareness poller. It is off by
	// default: it is an always-on workload against a dozen third parties, and
	// several of them rate-limit by source IP.
	SituationEnabled        bool
	SituationPollTick       time.Duration
	SituationMaxConcurrent  int
	AviationCacheMaxEntries int
	WatchPollConcurrency    int
	// Rate limits, per minute. Zero disables that limiter.
	PublicRateLimitPerMinute int
	AuthRateLimitPerMinute   int
	// OAuthRegisterRateLimitPerMinute bounds dynamic client registration per
	// IP. Kept low: it is unauthenticated and every call persists a row.
	OAuthRegisterRateLimitPerMinute int
	SituationRetention              time.Duration
	SituationDisabledLayers         []string
	// SituationUserAgent is load-bearing rather than courtesy: USGS, EMSC,
	// GDACS and OurAirports throttle or block a default Go user agent.
	SituationUserAgent string

	// Credentials for the optional situation layers. Each is absent by
	// default, and a layer without its credential reports itself unavailable
	// rather than failing — so an unconfigured deployment starts normally with
	// a smaller catalogue.
	NASAFirmsMapKey   string
	NOTAMClientID     string
	NOTAMClientSecret string
	ReliefWebAppName  string

	StripeSecretKey       string
	StripeWebhookSecret   string
	StripePriceID         string
	StripeSuccessURL      string
	StripeCancelURL       string
	StripePortalReturnURL string
	StripeAllowPromoCodes bool
	BillingDevMode        bool

	// AdminAPIToken guards the operator-only plan endpoint. Empty disables the
	// route entirely; see internal/httpapi/admin.go for the length interlock.
	AdminAPIToken string

	// MetricsSecret guards the /internal/metrics endpoint used by the
	// portfolio dashboard at facorreia.com/apps. Empty disables the route.
	MetricsSecret     string
	WatchPollInterval time.Duration
	SMTPHost          string
	SMTPPort          string
	SMTPUsername      string
	SMTPPassword      string
	SMTPFrom          string
	ResendAPIKey      string
	APNSKeyPath       string
	APNSKeyPEM        string
	APNSKeyID         string
	APNSTeamID        string
	APNSTopic         string
	APNSProduction    bool
	WebhookSigningKey string
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
}

func Load() (Config, error) {
	cfg := Config{
		Address:                  value("ADDR", "127.0.0.1:8080"),
		DatabaseURL:              os.Getenv("DATABASE_URL"),
		AutoMigrate:              envTruthy("AUTO_MIGRATE"),
		OIDCIssuerURL:            os.Getenv("OIDC_ISSUER_URL"),
		OIDCAudience:             os.Getenv("OIDC_AUDIENCE"),
		PublicBaseURL:            strings.TrimRight(value("PUBLIC_BASE_URL", "http://127.0.0.1:8080"), "/"),
		WebBaseURL:               strings.TrimRight(value("WEB_BASE_URL", "http://127.0.0.1:6969"), "/"),
		AviationstackKey:         os.Getenv("AVIATIONSTACK_API_KEY"),
		GoogleAPIKey:             os.Getenv("GOOGLE_API_KEY"),
		GenAIModel:               value("GENAI_MODEL", "gemini-2.5-flash"),
		SituationEnabled:         envTruthy("SITUATION_ENABLED"),
		SituationMaxConcurrent:   envInt("SITUATION_MAX_CONCURRENT", 4),
		AviationCacheMaxEntries:  envInt("AVIATION_CACHE_MAX_ENTRIES", aviation.DefaultCacheCapacity),
		WatchPollConcurrency:     envInt("WATCH_POLL_CONCURRENCY", 8),
		PublicRateLimitPerMinute: envInt("PUBLIC_RATE_LIMIT_PER_MINUTE", 60),
		AuthRateLimitPerMinute:   envInt("AUTH_RATE_LIMIT_PER_MINUTE", 300),

		OAuthRegisterRateLimitPerMinute: envInt("OAUTH_REGISTER_RATE_LIMIT_PER_MINUTE", 10),
		SituationDisabledLayers:         envList("SITUATION_DISABLED_LAYERS"),
		SituationUserAgent:              value("SITUATION_USER_AGENT", "skyvisor-insight/1.0 (+https://skyvisor.app)"),
		NASAFirmsMapKey:                 os.Getenv("NASA_FIRMS_MAP_KEY"),
		NOTAMClientID:                   os.Getenv("FAA_NOTAM_CLIENT_ID"),
		NOTAMClientSecret:               os.Getenv("FAA_NOTAM_CLIENT_SECRET"),
		ReliefWebAppName:                os.Getenv("RELIEFWEB_APPNAME"),
		StripeSecretKey:                 os.Getenv("STRIPE_SECRET_KEY"),
		StripeWebhookSecret:             os.Getenv("STRIPE_WEBHOOK_SECRET"),
		StripePriceID:                   os.Getenv("STRIPE_PRICE_ID"),
		StripeSuccessURL:                value("STRIPE_SUCCESS_URL", "http://127.0.0.1:6969/watches?upgraded=1"),
		StripeCancelURL:                 value("STRIPE_CANCEL_URL", "http://127.0.0.1:6969/watches?checkout=cancelled"),
		StripePortalReturnURL:           value("STRIPE_PORTAL_RETURN_URL", "http://127.0.0.1:6969/settings"),
		StripeAllowPromoCodes:           os.Getenv("STRIPE_ALLOW_PROMO_CODES") == "true" || os.Getenv("STRIPE_ALLOW_PROMO_CODES") == "1",
		BillingDevMode:                  os.Getenv("BILLING_DEV_MODE") == "true" || os.Getenv("BILLING_DEV_MODE") == "1",
		AdminAPIToken:                   os.Getenv("ADMIN_API_TOKEN"),
		MetricsSecret:                   os.Getenv("METRICS_SECRET"),
		WatchPollInterval:               45 * time.Second,
		SMTPHost:                        os.Getenv("SMTP_HOST"),
		ResendAPIKey:                    os.Getenv("RESEND_API_KEY"),
		SMTPPort:                        value("SMTP_PORT", "587"),
		SMTPUsername:                    os.Getenv("SMTP_USERNAME"),
		SMTPPassword:                    os.Getenv("SMTP_PASSWORD"),
		SMTPFrom:                        os.Getenv("SMTP_FROM"),
		APNSKeyPath:                     os.Getenv("APNS_KEY_PATH"),
		APNSKeyPEM:                      os.Getenv("APNS_KEY_PEM"),
		APNSKeyID:                       os.Getenv("APNS_KEY_ID"),
		APNSTeamID:                      os.Getenv("APNS_TEAM_ID"),
		APNSTopic:                       os.Getenv("APNS_TOPIC"),
		APNSProduction:                  os.Getenv("APNS_PRODUCTION") == "true" || os.Getenv("APNS_PRODUCTION") == "1",
		WebhookSigningKey:               os.Getenv("WEBHOOK_SIGNING_KEY"),
		ReadHeaderTimeout:               5 * time.Second,
		ReadTimeout:                     10 * time.Second,
		// Streaming responses such as SSE manage their own lifecycle, so an
		// absolute server write deadline would terminate healthy connections.
		WriteTimeout: 0,
		IdleTimeout:  60 * time.Second,
	}
	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("DATABASE_URL is required")
	}
	if cfg.OIDCIssuerURL == "" {
		return Config{}, errors.New("OIDC_ISSUER_URL is required")
	}
	issuer, err := url.Parse(cfg.OIDCIssuerURL)
	if err != nil || issuer.Scheme != "https" || issuer.Host == "" || issuer.User != nil || issuer.RawQuery != "" || issuer.Fragment != "" {
		return Config{}, errors.New("OIDC_ISSUER_URL must be an absolute HTTPS URL")
	}
	if cfg.OIDCAudience == "" {
		return Config{}, errors.New("OIDC_AUDIENCE is required")
	}
	if cfg.SituationPollTick, err = envDuration("SITUATION_POLL_TICK", 15*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.SituationRetention, err = envDuration("SITUATION_RETENTION", 720*time.Hour); err != nil {
		return Config{}, err
	}

	if err := resolveAssistant(&cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Assistant provider names. "openrouter-free" is the same API as "openrouter"
// on a different credential: the platform-owned key that backs the free tail.
const (
	ProviderGemini         = "gemini"
	ProviderOpenRouter     = "openrouter"
	ProviderOpenRouterFree = "openrouter-free"
)

// AssistantEntry is one resolved provider+model candidate, credential included.
type AssistantEntry struct {
	Provider string
	Model    string
	APIKey   string
	BaseURL  string
	// Free marks a zero-cost model, which is also where free-plan traffic
	// starts. OpenRouter marks these with a ":free" suffix.
	Free bool
}

// defaultFreeTail is the safety net appended to a synthesized chain: models
// that cost nothing and, critically, support response_format so itinerary
// import keeps working when the fallback is the only thing left.
var defaultFreeTail = []AssistantEntry{
	{Provider: ProviderOpenRouterFree, Model: "z-ai/glm-5.2:free"},
	{Provider: ProviderOpenRouterFree, Model: "nvidia/nemotron-3-super-120b-a12b:free"},
}

// resolveAssistant builds the ordered provider chain.
//
// ASSISTANT_CHAIN is authoritative when set. Otherwise the previous
// single-provider behaviour becomes the head and the free tail is appended,
// so existing deployments keep working and gain the safety net for free.
//
// An entry whose credential is missing is skipped rather than fatal: a
// checkout with no keys at all must still boot and still answer via the free
// tail. Only an unknown provider name is an error, because that is a typo.
// envDuration parses a duration variable, refusing to fall back silently: an
// operator who mistyped a cadence must be told, not quietly given the default.
func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a Go duration such as 15s: %w", key, err)
	}
	return parsed, nil
}

func envInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed < 1 {
		return fallback
	}
	return parsed
}

// envList splits a comma-separated variable, trimming each entry. Operators
// paste these from dashboards, where stray spaces are the norm.
func envList(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			values = append(values, trimmed)
		}
	}
	return values
}

func resolveAssistant(cfg *Config) error {
	cfg.OpenRouterAPIKey = os.Getenv("OPENROUTER_API_KEY")
	cfg.OpenRouterFallbackKey = firstSet(
		"LLM_PROVIDER_OPEN_ROUTER_API_KEY",
		"LLM_PROVIDER_OPENROUTER_APIKEY",
		"OPENROUTER_FALLBACK_API_KEY",
	)
	cfg.OpenRouterBaseURL = value("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1")
	cfg.AssistantFreePlanUsesFree = envTruthyDefault("ASSISTANT_FREE_PLAN_USES_FREE_MODELS", true)

	cooldown, err := time.ParseDuration(value("ASSISTANT_ENTRY_COOLDOWN", "5m"))
	if err != nil {
		return errors.New("ASSISTANT_ENTRY_COOLDOWN must be a Go duration such as 5m")
	}
	cfg.AssistantCooldown = cooldown

	wanted, err := assistantChainSpec(cfg)
	if err != nil {
		return err
	}

	seen := make(map[string]bool, len(wanted))
	for _, entry := range wanted {
		key := entry.Provider + "|" + entry.Model
		if seen[key] {
			continue
		}
		seen[key] = true

		resolved, ok := resolveEntry(cfg, entry)
		if !ok {
			cfg.AssistantSkipped = append(cfg.AssistantSkipped, entry.Provider+":"+entry.Model)
			continue
		}
		cfg.AssistantChain = append(cfg.AssistantChain, resolved)
	}

	if len(cfg.AssistantChain) > 0 {
		cfg.AssistantProvider = cfg.AssistantChain[0].Provider
		cfg.AssistantModel = cfg.AssistantChain[0].Model
	}
	return nil
}

// assistantChainSpec returns the requested chain before credentials are
// applied: either the parsed ASSISTANT_CHAIN, or the legacy single provider
// plus the free tail.
func assistantChainSpec(cfg *Config) ([]AssistantEntry, error) {
	if spec := strings.TrimSpace(os.Getenv("ASSISTANT_CHAIN")); spec != "" {
		return parseChain(spec)
	}

	var chain []AssistantEntry
	switch provider := os.Getenv("ASSISTANT_PROVIDER"); provider {
	case "":
		// Auto-detect, preserving the previous OpenRouter-first order.
		switch {
		case cfg.OpenRouterAPIKey != "":
			chain = append(chain, AssistantEntry{Provider: ProviderOpenRouter, Model: value("ASSISTANT_MODEL", "google/gemini-2.5-flash")})
		case cfg.GoogleAPIKey != "":
			chain = append(chain, AssistantEntry{Provider: ProviderGemini, Model: value("ASSISTANT_MODEL", cfg.GenAIModel)})
		}
	case ProviderGemini:
		chain = append(chain, AssistantEntry{Provider: ProviderGemini, Model: value("ASSISTANT_MODEL", cfg.GenAIModel)})
	case ProviderOpenRouter:
		chain = append(chain, AssistantEntry{Provider: ProviderOpenRouter, Model: value("ASSISTANT_MODEL", "google/gemini-2.5-flash")})
	default:
		return nil, errors.New("ASSISTANT_PROVIDER must be gemini or openrouter")
	}

	if !envTruthy("ASSISTANT_DISABLE_FREE_FALLBACK") {
		chain = append(chain, defaultFreeTail...)
	}
	return chain, nil
}

// parseChain reads "provider:model,provider:model". Model IDs contain colons
// of their own ("z-ai/glm-5.2:free"), so only the first one separates.
func parseChain(spec string) ([]AssistantEntry, error) {
	var chain []AssistantEntry
	for _, raw := range strings.Split(spec, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		provider, model, found := strings.Cut(raw, ":")
		provider = strings.TrimSpace(provider)
		model = strings.TrimSpace(model)
		if !found || provider == "" || model == "" {
			return nil, errors.New("ASSISTANT_CHAIN entries must look like provider:model, got " + raw)
		}
		switch provider {
		case ProviderGemini, ProviderOpenRouter, ProviderOpenRouterFree:
		default:
			return nil, errors.New("ASSISTANT_CHAIN has unknown provider " + provider)
		}
		chain = append(chain, AssistantEntry{Provider: provider, Model: model})
	}
	if len(chain) == 0 {
		return nil, errors.New("ASSISTANT_CHAIN is set but contains no entries")
	}
	return chain, nil
}

// resolveEntry attaches the credential for an entry. The second return is
// false when no credential is configured, meaning the entry is unusable.
func resolveEntry(cfg *Config, entry AssistantEntry) (AssistantEntry, bool) {
	entry.Free = strings.HasSuffix(entry.Model, ":free")
	switch entry.Provider {
	case ProviderGemini:
		entry.APIKey = cfg.GoogleAPIKey
	case ProviderOpenRouter:
		entry.APIKey = cfg.OpenRouterAPIKey
		entry.BaseURL = cfg.OpenRouterBaseURL
	case ProviderOpenRouterFree:
		// Prefer the platform key that funds the free lane; fall back to a
		// personal one so a developer with only OPENROUTER_API_KEY still gets
		// the free tail.
		entry.APIKey = cfg.OpenRouterFallbackKey
		if entry.APIKey == "" {
			entry.APIKey = cfg.OpenRouterAPIKey
		}
		entry.BaseURL = cfg.OpenRouterBaseURL
		entry.Free = true
	}
	return entry, entry.APIKey != ""
}

// firstSet returns the first non-empty env var among keys. It exists so one
// credential can carry several accepted spellings across the estate without
// each call site re-implementing the precedence.
func firstSet(keys ...string) string {
	for _, key := range keys {
		if current := strings.TrimSpace(os.Getenv(key)); current != "" {
			return current
		}
	}
	return ""
}

func value(key, fallback string) string {
	if current := os.Getenv(key); current != "" {
		return current
	}
	return fallback
}

// envTruthyDefault is envTruthy with an explicit value for the unset case.
func envTruthyDefault(key string, fallback bool) bool {
	if strings.TrimSpace(os.Getenv(key)) == "" {
		return fallback
	}
	return envTruthy(key)
}

// envTruthy is true for 1/true/yes/on (case-insensitive). Empty is false.
func envTruthy(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
