package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/agentinbox"
	"github.com/SkyvisorInsights/skyvisor-api/internal/assistant"
	"github.com/SkyvisorInsights/skyvisor-api/internal/auth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/billing"
	"github.com/SkyvisorInsights/skyvisor-api/internal/config"
	"github.com/SkyvisorInsights/skyvisor-api/internal/database"
	"github.com/SkyvisorInsights/skyvisor-api/internal/devices"
	"github.com/SkyvisorInsights/skyvisor-api/internal/events"
	"github.com/SkyvisorInsights/skyvisor-api/internal/httpapi"
	"github.com/SkyvisorInsights/skyvisor-api/internal/integrations"
	"github.com/SkyvisorInsights/skyvisor-api/internal/notify"
	"github.com/SkyvisorInsights/skyvisor-api/internal/oauth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/operations"
	"github.com/SkyvisorInsights/skyvisor-api/internal/pats"
	"github.com/SkyvisorInsights/skyvisor-api/internal/push"
	"github.com/SkyvisorInsights/skyvisor-api/internal/services"
	"github.com/SkyvisorInsights/skyvisor-api/internal/shares"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/feeds"
	"github.com/SkyvisorInsights/skyvisor-api/internal/teams"
	"github.com/SkyvisorInsights/skyvisor-api/internal/telemetry"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trustshares"
	"github.com/SkyvisorInsights/skyvisor-api/internal/usage"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
	"github.com/jackc/pgx/v5/pgxpool"
)

func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}

	shutdownTracing, err := telemetry.SetupTracing(ctx, "skyvisor-api")
	if err != nil {
		return fmt.Errorf("setup tracing: %w", err)
	}
	defer func() {
		flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer flushCancel()
		if err := shutdownTracing(flushCtx); err != nil {
			slog.Error("shutdown tracing", "error", err)
		}
	}()

	flushSentry, err := telemetry.SetupSentry("skyvisor-api")
	if err != nil {
		return fmt.Errorf("setup sentry: %w", err)
	}
	defer flushSentry()

	poolConfig, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	poolConfig.MaxConns = 10
	poolConfig.MinIdleConns = 2
	poolConfig.MaxConnLifetime = 30 * time.Minute
	poolConfig.MaxConnIdleTime = 5 * time.Minute
	poolConfig.HealthCheckPeriod = time.Minute

	startupCtx, startupCancel := context.WithTimeout(ctx, 15*time.Second)
	defer startupCancel()
	pool, err := pgxpool.NewWithConfig(startupCtx, poolConfig)
	if err != nil {
		return fmt.Errorf("create PostgreSQL pool: %w", err)
	}
	defer pool.Close()
	if err := pool.Ping(startupCtx); err != nil {
		return fmt.Errorf("connect to PostgreSQL: %w", err)
	}

	// Production uses the Helm migrate Job. Locally set AUTO_MIGRATE=true so
	// schema applies without a separate go run ./cmd/migrate.
	if cfg.AutoMigrate {
		if err := database.Migrate(cfg.DatabaseURL); err != nil {
			return fmt.Errorf("run migrations: %w", err)
		}
		slog.Info("database migrations applied on startup")
	}

	identity, err := auth.NewOIDCVerifier(ctx, cfg.OIDCIssuerURL, cfg.OIDCAudience)
	if err != nil {
		return err
	}

	var ai assistant.Service
	var importer assistant.Importer
	for _, skipped := range cfg.AssistantSkipped {
		slog.Info("assistant provider skipped; no credential configured", "entry", skipped)
	}
	entries := make([]assistant.ChainEntry, 0, len(cfg.AssistantChain))
	for _, entry := range cfg.AssistantChain {
		built, err := buildAssistant(startupCtx, entry)
		if err != nil {
			return fmt.Errorf("initialize assistant %s/%s: %w", entry.Provider, entry.Model, err)
		}
		entries = append(entries, built)
		slog.Info("assistant provider ready", "provider", entry.Provider, "model", entry.Model, "free", entry.Free)
	}
	if len(entries) == 0 {
		slog.Warn("no assistant provider configured; assistant and itinerary import are disabled")
	} else {
		chain := assistant.NewChain(entries, cfg.AssistantCooldown, cfg.AssistantFreePlanUsesFree)
		ai, importer = chain, chain
	}

	// Situation monitoring is opt-in: the scheduler is an always-on workload
	// against a dozen third parties, several of which rate-limit by source IP.
	var situationService *services.Situation
	var situationScheduler *situation.Scheduler
	if cfg.SituationEnabled {
		registry := situation.NewRegistry(feeds.All(feeds.Options{
			UserAgent:         cfg.SituationUserAgent,
			FIRMSMapKey:       cfg.NASAFirmsMapKey,
			NOTAMClientID:     cfg.NOTAMClientID,
			NOTAMClientSecret: cfg.NOTAMClientSecret,
			ReliefWebAppName:  cfg.ReliefWebAppName,
		})...)
		situationStore := situation.NewPostgresStore(pool)
		situationService = services.NewSituation(registry, situationStore)
		// Point lookups are request-scoped rather than polled: these upstreams
		// answer about a location, and there is no "everywhere" to poll.
		situationService.Sampler = feeds.NewPoint(feeds.PointOptions{}, cfg.SituationUserAgent)
		situationScheduler = situation.NewScheduler(registry, situationStore)
		situationScheduler.Tick = cfg.SituationPollTick
		situationScheduler.MaxConcurrent = cfg.SituationMaxConcurrent
		situationScheduler.Disabled = cfg.SituationDisabledLayers
		situationScheduler.Retention = cfg.SituationRetention
		situationScheduler.Places = feeds.NewOurAirports("", cfg.SituationUserAgent)
		// Every replica runs this loop. Without single-writer election, N
		// replicas make N times the requests against one cluster egress IP,
		// and several of these providers ban by IP.
		situationLease := situation.NewPostgresLease(pool)
		situationScheduler.Lease = situationLease

		// Registered after the pool's own Close, so it runs before it: defers
		// unwind last-in-first-out. A held lease keeps a connection checked out
		// and pgxpool.Close waits for every connection to return, so shutting
		// down without releasing hangs the process with nothing logged to say
		// why. The scheduler also releases on its own context, but that races
		// this path and cannot be relied on to win.
		defer situationLease.Release(context.Background())
	} else {
		slog.Warn("situation monitoring disabled", "reason", "SITUATION_ENABLED is not set")
	}

	hub := events.NewHub()
	if situationScheduler != nil {
		// Set after the hub exists rather than at construction: situation
		// events describe the world, so they go out over Broadcast rather than
		// Publish, and the scheduler is built before the hub is.
		situationScheduler.Broadcaster = hub
	}
	flightSource := aviation.NewCachedSource(aviation.New(cfg.AviationstackKey), 45*time.Second, 200*time.Millisecond, cfg.AviationCacheMaxEntries)
	accountStore := accounts.NewPostgresStore(pool)
	inboxStore := agentinbox.NewPostgresStore(pool)
	watchStore := watches.NewPostgresStore(pool)
	deviceStore := devices.NewPostgresStore(pool)
	mailer := notify.New(notify.Config{
		Host:         cfg.SMTPHost,
		Port:         cfg.SMTPPort,
		Username:     cfg.SMTPUsername,
		Password:     cfg.SMTPPassword,
		From:         cfg.SMTPFrom,
		ResendAPIKey: cfg.ResendAPIKey,
	})
	billingService := billing.New(billing.Config{
		SecretKey:           cfg.StripeSecretKey,
		WebhookSecret:       cfg.StripeWebhookSecret,
		PriceID:             cfg.StripePriceID,
		SuccessURL:          cfg.StripeSuccessURL,
		CancelURL:           cfg.StripeCancelURL,
		PortalReturnURL:     cfg.StripePortalReturnURL,
		AllowPromotionCodes: cfg.StripeAllowPromoCodes,
		DevMode:             cfg.BillingDevMode,
	})
	if billingService.Configured() && billingService.LiveMode() {
		slog.Info("stripe live mode enabled")
	}

	var apnsPusher push.Pusher
	if apns, apnsErr := push.NewAPNS(push.Config{
		KeyPath:    cfg.APNSKeyPath,
		KeyPEM:     cfg.APNSKeyPEM,
		KeyID:      cfg.APNSKeyID,
		TeamID:     cfg.APNSTeamID,
		Topic:      cfg.APNSTopic,
		Production: cfg.APNSProduction,
	}); apnsErr == nil {
		apnsPusher = apns
		slog.Info("apns push enabled", "production", cfg.APNSProduction, "topic", cfg.APNSTopic)
	} else if !errors.Is(apnsErr, push.ErrNotConfigured) {
		return fmt.Errorf("initialize apns: %w", apnsErr)
	} else {
		slog.Warn("apns not configured; ios push alerts will log only")
	}
	pusher := push.MultiPusher{APNS: apnsPusher, Fallback: push.LogPusher{}}
	integrationService := integrations.New(integrations.NewPostgresStore(pool), cfg.WebhookSigningKey)
	if integrationService == nil {
		slog.Warn("webhook integrations disabled; set WEBHOOK_SIGNING_KEY to at least 32 characters")
	}

	handler := httpapi.New(httpapi.Dependencies{
		Auth:          identity,
		Accounts:      accountStore,
		Trips:         trips.NewPostgresStore(pool),
		Watches:       watchStore,
		Shares:        shares.NewPostgresStore(pool),
		Devices:       deviceStore,
		Teams:         teams.NewPostgresStore(pool),
		Usage:         usage.NewPostgresStore(pool),
		Operations:    operations.NewPostgresStore(pool),
		TrustShares:   trustshares.NewPostgresStore(pool),
		Integrations:  integrationService,
		PATs:          pats.NewPostgresStore(pool),
		OAuth:         oauth.NewPostgresStore(pool),
		AgentInbox:    inboxStore,
		Flights:       flightSource,
		Assistant:     ai,
		Situation:     situationService,
		Importer:      importer,
		Hub:           hub,
		Billing:       billingService,
		AdminToken:    cfg.AdminAPIToken,
		MetricsSecret: cfg.MetricsSecret,
		DB:            pool,
		RateLimits: httpapi.RateLimitConfig{
			PublicPerMinute:        cfg.PublicRateLimitPerMinute,
			AuthenticatedPerMinute: cfg.AuthRateLimitPerMinute,
			OAuthRegisterPerMinute: cfg.OAuthRegisterRateLimitPerMinute,
		},
		OAuthConfig: httpapi.OAuthConfig{
			PublicBaseURL: cfg.PublicBaseURL,
			WebBaseURL:    cfg.WebBaseURL,
		},
		Mailer: mailer,
		Ready:  pool.Ping,
	})
	server := &http.Server{
		Addr:              cfg.Address,
		Handler:           handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    1 << 20,
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
	}

	worker := &watches.Worker{
		Store:    watchStore,
		Inbox:    inboxStore,
		Accounts: accountStore,
		Devices:  deviceStore,
		Flights:  flightSource,
		Hub:      hub,
		Mailer:   mailer,
		Push:     pusher,
		Interval: cfg.WatchPollInterval,

		MaxConcurrent: cfg.WatchPollConcurrency,
	}
	go worker.Run(ctx)

	if situationScheduler != nil {
		go situationScheduler.Run(ctx)
	}

	serverErrors := make(chan error, 1)
	go func() {
		slog.Info("skyvisor api listening",
			"address", cfg.Address,
			"billing_dev_mode", billingService.DevMode(),
			"stripe_configured", billingService.Configured(),
			"apns_configured", apnsPusher != nil && apnsPusher.Configured(),
		)
		if serveErr := server.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			serverErrors <- serveErr
		}
	}()

	select {
	case <-ctx.Done():
	case err := <-serverErrors:
		return fmt.Errorf("serve API: %w", err)
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown API: %w", err)
	}
	return nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		slog.Error("API stopped", "error", err)
		os.Exit(1)
	}
}

// buildAssistant turns one resolved config entry into a chain entry. Both
// concrete clients satisfy Service and Importer, so each entry can serve
// questions and itinerary extraction alike.
func buildAssistant(ctx context.Context, entry config.AssistantEntry) (assistant.ChainEntry, error) {
	built := assistant.ChainEntry{Provider: entry.Provider, Model: entry.Model, Free: entry.Free}
	switch entry.Provider {
	case config.ProviderGemini:
		client, err := assistant.NewGemini(ctx, entry.APIKey, entry.Model)
		if err != nil {
			return assistant.ChainEntry{}, err
		}
		built.Service, built.Importer = client, client
	default:
		client, err := assistant.NewOpenAICompatibleAs(entry.Provider, entry.BaseURL, entry.APIKey, entry.Model)
		if err != nil {
			return assistant.ChainEntry{}, err
		}
		built.Service, built.Importer = client, client
	}
	return built, nil
}
