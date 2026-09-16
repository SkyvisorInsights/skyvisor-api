package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/agentinbox"
	"github.com/SkyvisorInsights/skyvisor-api/internal/assistant"
	"github.com/SkyvisorInsights/skyvisor-api/internal/auth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/billing"
	"github.com/SkyvisorInsights/skyvisor-api/internal/connections"
	"github.com/SkyvisorInsights/skyvisor-api/internal/devices"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/events"
	"github.com/SkyvisorInsights/skyvisor-api/internal/integrations"
	"github.com/SkyvisorInsights/skyvisor-api/internal/notify"
	"github.com/SkyvisorInsights/skyvisor-api/internal/oauth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/operations"
	"github.com/SkyvisorInsights/skyvisor-api/internal/pats"
	"github.com/SkyvisorInsights/skyvisor-api/internal/services"
	"github.com/SkyvisorInsights/skyvisor-api/internal/shares"
	"github.com/SkyvisorInsights/skyvisor-api/internal/teams"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trustshares"
	"github.com/SkyvisorInsights/skyvisor-api/internal/usage"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
	"github.com/getsentry/sentry-go"
	sentryhttp "github.com/getsentry/sentry-go/http"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riandyrn/otelchi"
)

type Dependencies struct {
	Auth         auth.Verifier
	Accounts     accounts.Store
	Trips        trips.Store
	Watches      watches.Store
	Shares       shares.Store
	Devices      devices.Store
	Teams        teams.Store
	Usage        usage.Store
	Operations   operations.Store
	TrustShares  trustshares.Store
	Integrations *integrations.Service
	PATs         pats.Store
	OAuth        oauth.Store
	AgentInbox   agentinbox.Store
	Flights      aviation.Source
	Assistant    assistant.Service
	Situation    *services.Situation
	Importer     assistant.Importer
	Hub          *events.Hub
	Billing      *billing.Service
	Mailer       notify.Mailer
	Ready        func(context.Context) error

	// AdminToken guards the operator-only plan endpoint. Empty, or shorter than
	// minAdminTokenLength, and the route is never mounted.
	AdminToken string

	// MetricsSecret guards the /internal/metrics endpoint used by the
	// portfolio dashboard at facorreia.com/apps. Uses the same length check as
	// AdminToken; empty or too-short disables the route.
	MetricsSecret string

	// DB is the raw connection pool, used only by the /internal/metrics handler.
	DB *pgxpool.Pool

	// RateLimits bounds request rates. Zero values disable limiting.
	RateLimits RateLimitConfig

	// OAuthConfig carries the origins the authorization server advertises.
	// The OAuth routes are mounted only when it and OAuth are both set.
	OAuthConfig OAuthConfig
}

func New(deps Dependencies) http.Handler {
	if deps.Hub == nil {
		deps.Hub = events.NewHub()
	}
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(otelchi.Middleware("skyvisor-api", otelchi.WithChiRoutes(r)))
	if sentry.CurrentHub().Client() != nil {
		// Repanic so Recoverer (below) still converts the panic into a 500.
		r.Use(sentryhttp.New(sentryhttp.Options{Repanic: true}).Handle)
	}
	r.Use(middleware.Recoverer)
	r.Use(securityHeaders)

	// Compression is opt-in by content type, which is what keeps it away from
	// the event stream: text/event-stream is not listed, so SSE frames are
	// passed through unbuffered. Compressing them would batch or stall
	// delivery and make the connection look hung.
	//
	// application/geo+json has to be named explicitly — chi's default set does
	// not include it, and the layer endpoint is the main reason for
	// compressing at all: a busy hazard layer is a few hundred polygons of
	// highly repetitive JSON, refetched every sixty seconds by every open tab.
	r.Use(middleware.Compress(5,
		"application/json",
		"application/geo+json",
		"text/csv",
	))
	// Scraped in-cluster by Grafana Alloy via the prometheus.io/scrape pod
	// annotation, which presents no credentials, so this sits outside the OIDC
	// group alongside the health probes.
	metrics := newMetricsRegistry()
	r.Use(metrics.middleware)
	r.Handle("/metrics", metrics.handler())
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if deps.Ready != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := deps.Ready(ctx); err != nil {
				slog.WarnContext(r.Context(), "readiness check failed", "error", err)
				writeError(w, http.StatusServiceUnavailable, "not_ready", "Service dependencies are unavailable")
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	// Stripe webhooks are unauthenticated; signature verification is the gate.
	r.Post("/v1/billing/webhook", stripeWebhook(deps.Billing, deps.Accounts))
	// Operator-only, and deliberately outside the OIDC group: it is guarded by
	// its own shared secret, so a user identity token cannot reach it. Mounted
	// only when that secret is configured and long enough to be worth having.
	if adminTokenUsable(deps.AdminToken) {
		r.Post("/v1/admin/accounts/{id}/plan", setAccountPlan(deps.Accounts, strings.TrimSpace(deps.AdminToken)))
	} else if strings.TrimSpace(deps.AdminToken) != "" {
		slog.Warn("admin plan endpoint not mounted: ADMIN_API_TOKEN is shorter than the minimum",
			"minimum_length", minAdminTokenLength)
	}
	// Internal operator endpoint: total account count for the portfolio dashboard.
	// Guarded by METRICS_SECRET with the same length check as ADMIN_API_TOKEN.
	if adminTokenUsable(deps.MetricsSecret) && deps.DB != nil {
		r.Get("/internal/metrics", metricsUsersHandler(deps.DB, strings.TrimSpace(deps.MetricsSecret)))
	}
	// Public routes carry no credential and still reach Postgres and the metered
	// upstream provider, so they are limited by client IP. Health probes and
	// /metrics stay outside this group: the kubelet and the scraper must never
	// be throttled.
	r.Group(func(public chi.Router) {
		public.Use(limitByIP(deps.RateLimits.PublicPerMinute))
		// Public pickup page for shared watches (no auth).
		public.Get("/public/shares/{token}", publicShare(deps.Shares, deps.Flights))
		// Public, revocable trust report snapshot (no auth).
		public.Get("/public/trust-shares/{token}", publicTrustShare(deps.TrustShares))
	})

	// OAuth authorization server for MCP clients. These routes carry no
	// bearer token by definition: they are how a client obtains one.
	if deps.OAuth != nil && deps.OAuthConfig.usable() {
		r.Group(func(pub chi.Router) {
			pub.Use(limitByIP(deps.RateLimits.PublicPerMinute))
			pub.Get("/.well-known/oauth-authorization-server", authorizationServerMetadata(deps.OAuthConfig))
			pub.Get("/oauth/authorize", authorize(deps.OAuth, deps.OAuthConfig))
			pub.Post("/oauth/token", tokenEndpoint(deps.OAuth, deps.PATs))
			pub.Post("/oauth/revoke", revokeEndpoint(deps.PATs))
		})
		// Registration is the only unauthenticated endpoint that writes, so
		// it gets its own tighter budget rather than sharing the public one
		// with read routes.
		r.Group(func(reg chi.Router) {
			reg.Use(limitByIP(deps.RateLimits.OAuthRegisterPerMinute))
			reg.Post("/oauth/register", registerClient(deps.OAuth))
		})
	} else if deps.OAuth != nil {
		slog.Warn("oauth routes not mounted: PUBLIC_BASE_URL or WEB_BASE_URL is empty")
	}

	r.Route("/v1", func(api chi.Router) {
		api.Use(bearerAuth(deps.Auth, deps.PATs))
		api.Use(resolveAccount(deps.Accounts))
		// After resolveAccount, so the limiter keys on the account rather than
		// the address several colleagues share.
		api.Use(skipSSE(limitByAccount(deps.RateLimits.AuthenticatedPerMinute)))
		// Scope enforcement sits before metering so a request the grant does
		// not permit is refused rather than counted against a quota.
		api.Use(requireOAuthScope)
		api.Use(mcpMetering(deps.Usage))
		if deps.PATs != nil {
			api.Get("/pats", listPATs(deps.PATs))
			api.Post("/pats", createPAT(deps.PATs))
			api.Delete("/pats/{id}", revokePAT(deps.PATs))
		}
		if deps.OAuth != nil {
			// Consent approval is authenticated as the signed-in user, so it
			// belongs inside /v1 rather than with the public OAuth routes.
			api.Post("/oauth/authorize", approveAuthorization(deps.OAuth))
			api.Get("/oauth/clients/{clientID}", describeClient(deps.OAuth))
		}
		api.Get("/me", meHandler(deps.Watches))
		api.Patch("/me/preferences", updatePreferences(deps.Accounts, deps.Watches))
		api.Get("/usage", getUsageHandler(deps.Usage, deps.Watches))
		if deps.AgentInbox != nil {
			// The durable counterpart to the SSE stream: the hub drops events
			// for consumers that are not connected, and an agent is
			// disconnected between turns.
			api.Get("/agent/inbox", listAgentInbox(deps.AgentInbox))
			api.Post("/agent/inbox/ack", ackAgentInbox(deps.AgentInbox))
		}
		api.Get("/operations/dashboard", operationsDashboardHandler(deps.Watches, deps.Trips))
		api.Get("/operations/cases", listOperationalCases(deps.Operations))
		api.Post("/operations/cases", createOperationalCase(deps.Operations, deps.Integrations))
		api.Get("/operations/cases/{id}", getOperationalCase(deps.Operations))
		api.Patch("/operations/cases/{id}", updateOperationalCase(deps.Operations, deps.Integrations))
		api.Post("/operations/cases/{id}/decisions", createDecisionRecord(deps.Operations, deps.Integrations))
		api.Post("/operations/cases/{id}/decisions/{decisionID}/action", recordDecisionAction(deps.Operations, deps.Integrations))
		api.Post("/operations/cases/{id}/decisions/{decisionID}/outcome", recordDecisionOutcome(deps.Operations, deps.Integrations))
		api.Get("/operations/trust", decisionTrustMetrics(deps.Operations))
		api.Post("/operations/trust/share", createTrustShare(deps.Operations, deps.TrustShares))
		api.Get("/operations/trust/shares", listTrustShares(deps.Operations, deps.TrustShares))
		api.Delete("/trust-shares/{token}", revokeTrustShare(deps.Operations, deps.TrustShares))
		api.Get("/integrations/webhooks", listWebhookIntegrations(deps.Integrations))
		api.Post("/integrations/webhooks", createWebhookIntegration(deps.Integrations))
		api.Delete("/integrations/webhooks/{id}", deleteWebhookIntegration(deps.Integrations))
		api.Post("/integrations/webhooks/{id}/test", testWebhookIntegration(deps.Integrations))
		api.Get("/flights", listFlightsHandler(deps.Flights))
		api.Get("/flights/{number}", flightHandler(deps.Flights))
		api.Get("/airports/{iata}/board", airportBoardHandler(deps.Flights))
		api.Get("/analytics", analyticsHandler(deps.Flights))
		api.Get("/analytics/export.csv", analyticsExportHandler(deps.Flights))
		api.Get("/situation/layers", situationLayersHandler(deps.Situation))
		api.Get("/situation/layers/{layer}", situationLayerGeoJSONHandler(deps.Situation))
		api.Get("/situation/news", situationNewsHandler(deps.Situation))
		api.Get("/situation/point", situationPointHandler(deps.Situation))
		api.Get("/trips", listTrips(deps.Trips, deps.Flights))
		api.Get("/trips/{id}", getTrip(deps.Trips, deps.Flights))
		api.Post("/trips/{id}/what-if", whatIfHandler(deps.Trips, deps.Flights, deps.Assistant, deps.Usage))
		api.Post("/trips", createTrip(deps.Trips, deps.Watches, deps.Flights, deps.Accounts))
		api.Post("/trips/import", importTrip(deps.Importer, deps.Trips, deps.Watches, deps.Flights, deps.Accounts))
		api.Post("/trips/import/pdf", importTripPDF(deps.Importer, deps.Trips, deps.Watches, deps.Flights, deps.Accounts))
		api.Delete("/trips/{id}", deleteTrip(deps.Trips))
		api.Get("/watches", listWatchesWithShares(deps.Watches, deps.Shares, deps.Teams))
		api.Post("/watches", createWatch(deps.Watches, deps.Accounts, deps.Flights, deps.Teams))
		api.Delete("/watches/{id}", deleteWatch(deps.Watches))
		api.Post("/watches/{id}/share", createShare(deps.Shares, deps.Watches))
		api.Delete("/shares/{token}", revokeShare(deps.Shares))
		api.Get("/logistics/overview", logisticsOverviewHandler(deps.Flights))
		api.Get("/team", getTeamHandler(deps.Teams))
		api.Post("/team", createTeamHandler(deps.Teams))
		api.Post("/team/join", joinTeamHandler(deps.Teams))
		api.Post("/devices", registerDevice(deps.Devices))
		api.Post("/billing/checkout", createCheckout(deps.Billing, deps.Accounts))
		api.Post("/billing/portal", createPortal(deps.Billing))
		api.Post("/billing/dev-activate-pro", devActivatePro(deps.Billing, deps.Accounts))
		api.Post("/billing/dev-activate-business", devActivateBusiness(deps.Billing, deps.Accounts))
		api.Post("/assistant", assistantHandler(deps.Assistant, deps.Trips, deps.Flights, deps.Usage))
		api.Get("/events", eventStream(deps.Hub))
	})
	return r
}

func flightHandler(source aviation.Source) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flight, err := source.Flight(r.Context(), chi.URLParam(r, "number"))
		if errors.Is(err, aviation.ErrNotFound) {
			writeError(w, http.StatusNotFound, "flight_not_found", "Flight not found")
			return
		}
		if errors.Is(err, aviation.ErrUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "provider_unavailable", "Flight provider is not configured")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "lookup flight", "error", err)
			writeError(w, http.StatusBadGateway, "provider_error", "Unable to fetch flight")
			return
		}
		writeJSON(w, http.StatusOK, flight)
	}
}

func listFlightsHandler(source aviation.Source) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lister, ok := source.(aviation.FlightLister)
		if !ok {
			writeError(w, http.StatusNotImplemented, "not_supported", "Live flight listing is unavailable")
			return
		}
		q := aviation.ListQuery{
			Airline: r.URL.Query().Get("airline"),
			DepIATA: r.URL.Query().Get("dep_iata"),
			ArrIATA: r.URL.Query().Get("arr_iata"),
			Status:  r.URL.Query().Get("status"),
		}
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				q.Limit = n
			}
		}
		flights, err := lister.ListFlights(r.Context(), q)
		if errors.Is(err, aviation.ErrUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "provider_unavailable", "Flight provider is not configured")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "list flights", "error", err)
			writeError(w, http.StatusBadGateway, "provider_error", "Unable to list flights")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": flights})
	}
}

func listTrips(store trips.Store, flights aviation.Source) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		items, err := store.List(r.Context(), account.ID)
		if err != nil {
			slog.ErrorContext(r.Context(), "list trips", "error", err)
			writeError(w, 500, "internal_error", "Unable to list trips")
			return
		}
		enrichAndRisk(r.Context(), items, flights)
		writeJSON(w, http.StatusOK, map[string]any{"data": items})
	}
}

func getTrip(store trips.Store, flights aviation.Source) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		id := chi.URLParam(r, "id")
		if _, err := uuid.Parse(id); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_trip_id", "Trip ID must be a UUID")
			return
		}
		trip, err := store.Get(r.Context(), account.ID, id)
		if errors.Is(err, trips.ErrNotFound) {
			writeError(w, http.StatusNotFound, "trip_not_found", "Trip not found")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "get trip", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load trip")
			return
		}
		items := []domain.Trip{trip}
		enrichAndRisk(r.Context(), items, flights)
		writeJSON(w, http.StatusOK, items[0])
	}
}

func enrichAndRisk(ctx context.Context, items []domain.Trip, flights aviation.Source) {
	enrichTrips(ctx, items, flights)
	for i := range items {
		connections.Annotate(&items[i])
	}
}

func enrichTrips(ctx context.Context, items []domain.Trip, flights aviation.Source) {
	if flights == nil || len(items) == 0 {
		return
	}
	cache := make(map[string]*domain.Flight)
	for i := range items {
		for j := range items[i].Segments {
			number := items[i].Segments[j].FlightNumber
			if number == "" {
				continue
			}
			if cached, ok := cache[number]; ok {
				items[i].Segments[j].Live = cached
				continue
			}
			lookupCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			flight, err := flights.Flight(lookupCtx, number)
			cancel()
			if err != nil {
				cache[number] = nil
				continue
			}
			copyFlight := flight
			cache[number] = &copyFlight
			items[i].Segments[j].Live = &copyFlight
		}
	}
}

func createTrip(store trips.Store, watchStore watches.Store, flights aviation.Source, accountsStore accounts.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		var input domain.CreateTrip
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		if err := normalizeTrip(&input); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_trip", err.Error())
			return
		}
		created, err := store.Create(r.Context(), account.ID, input)
		if err != nil {
			slog.ErrorContext(r.Context(), "create trip", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to create trip")
			return
		}
		auto := watches.AutoStart(r.Context(), account, created, watchStore, flights)
		if len(auto.Started) > 0 && accountsStore != nil && account.Plan == domain.PlanFree && !account.ProTrialUsed {
			_ = accountsStore.MarkProTrialUsed(r.Context(), account.ID)
		}
		created.AutoWatches = &auto
		items := []domain.Trip{created}
		enrichAndRisk(r.Context(), items, flights)
		writeJSON(w, http.StatusCreated, items[0])
	}
}

func importTrip(importer assistant.Importer, store trips.Store, watchStore watches.Store, flights aviation.Source, accountsStore accounts.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if importer == nil {
			writeError(w, http.StatusServiceUnavailable, "import_unavailable", "Itinerary import is not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		var request domain.ImportTripRequest
		if err := decodeJSON(w, r, &request); err != nil {
			return
		}
		request.Text = strings.TrimSpace(request.Text)
		if request.Text == "" || len(request.Text) > 20000 {
			writeError(w, http.StatusUnprocessableEntity, "invalid_text", "Provide the booking text, at most 20000 characters")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		importFromText(ctx, w, r, importer, request.Text, account, store, watchStore, flights, accountsStore)
	}
}

// maxPDFBytes bounds uploaded e-tickets. Most are well under 1MB; the cap
// protects the extractor and the model from oversized input.
const maxPDFBytes = 10 << 20

func importTripPDF(importer assistant.Importer, store trips.Store, watchStore watches.Store, flights aviation.Source, accountsStore accounts.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if importer == nil {
			writeError(w, http.StatusServiceUnavailable, "import_unavailable", "Itinerary import is not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxPDFBytes+1<<16)
		if err := r.ParseMultipartForm(maxPDFBytes); err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", "The PDF must be at most 10MB")
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "missing_file", "Attach a PDF e-ticket in the 'file' field")
			return
		}
		defer func() { _ = file.Close() }()
		if header.Size > maxPDFBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "file_too_large", "The PDF must be at most 10MB")
			return
		}

		text, err := extractPDFText(file, header.Size)
		if err != nil {
			slog.ErrorContext(r.Context(), "extract pdf text", "error", err)
			writeError(w, http.StatusUnprocessableEntity, "unreadable_pdf", "Could not read text from that PDF. It may be a scanned image; paste the text instead")
			return
		}
		text = strings.TrimSpace(text)
		if text == "" {
			writeError(w, http.StatusUnprocessableEntity, "empty_pdf", "No text found in that PDF. It may be a scanned image; paste the text instead")
			return
		}
		if len(text) > 20000 {
			text = text[:20000]
		}

		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		importFromText(ctx, w, r, importer, text, account, store, watchStore, flights, accountsStore)
	}
}

// importFromText runs the shared extract → validate → persist → auto-watch
// pipeline used by both the paste-text and PDF import paths.
func importFromText(ctx context.Context, w http.ResponseWriter, r *http.Request, importer assistant.Importer, text string, account accounts.Account, store trips.Store, watchStore watches.Store, flights aviation.Source, accountsStore accounts.Store) {
	itinerary, err := importer.ExtractItinerary(assistant.WithPlan(ctx, account.Plan), text)
	if errors.Is(err, assistant.ErrNoItinerary) {
		writeError(w, http.StatusUnprocessableEntity, "no_itinerary", "No flights were found in the provided text")
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "extract itinerary", "error", err)
		writeAssistantError(w, err, "import_error", "Itinerary import is temporarily unavailable")
		return
	}

	input := itinerary.ToCreateTrip()
	if err := normalizeTrip(&input); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_itinerary", "The extracted itinerary is invalid: "+err.Error())
		return
	}
	created, err := store.Create(r.Context(), account.ID, input)
	if err != nil {
		slog.ErrorContext(r.Context(), "create imported trip", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Unable to save the imported trip")
		return
	}
	auto := watches.AutoStart(r.Context(), account, created, watchStore, flights)
	if len(auto.Started) > 0 && accountsStore != nil && account.Plan == domain.PlanFree && !account.ProTrialUsed {
		_ = accountsStore.MarkProTrialUsed(r.Context(), account.ID)
	}
	created.AutoWatches = &auto
	items := []domain.Trip{created}
	enrichAndRisk(r.Context(), items, flights)
	writeJSON(w, http.StatusCreated, items[0])
}

func deleteTrip(store trips.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		id := chi.URLParam(r, "id")
		if _, err := uuid.Parse(id); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalid_trip_id", "Trip ID must be a UUID")
			return
		}
		err := store.Delete(r.Context(), account.ID, id)
		if errors.Is(err, trips.ErrNotFound) {
			writeError(w, http.StatusNotFound, "trip_not_found", "Trip not found")
			return
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "delete trip", "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Unable to delete trip")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func assistantHandler(service assistant.Service, tripStore trips.Store, flights aviation.Source, usageStore usage.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			writeError(w, 503, "assistant_unavailable", "Assistant is not configured")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		if !consumeAssistantUsage(usageStore, account, w, r) {
			return
		}
		var input domain.AssistantRequest
		if err := decodeJSON(w, r, &input); err != nil {
			return
		}
		input.Question = strings.TrimSpace(input.Question)
		if input.Question == "" || len(input.Question) > 2000 {
			writeError(w, 422, "invalid_question", "Question must contain 1 to 2000 characters")
			return
		}
		input.TripID = strings.TrimSpace(input.TripID)

		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()

		// Tag the context with the plan so the chain can keep free accounts on
		// free models instead of spending paid credit.
		ctx = assistant.WithPlan(ctx, account.Plan)

		grounded := false
		var answer assistant.Answer
		var err error
		if input.TripID != "" {
			if _, parseErr := uuid.Parse(input.TripID); parseErr != nil {
				writeError(w, http.StatusUnprocessableEntity, "invalid_trip_id", "Trip ID must be a UUID")
				return
			}
			trip, tripErr := tripStore.Get(ctx, account.ID, input.TripID)
			if errors.Is(tripErr, trips.ErrNotFound) {
				writeError(w, http.StatusNotFound, "trip_not_found", "Trip not found")
				return
			}
			if tripErr != nil {
				slog.ErrorContext(r.Context(), "load trip for assistant", "error", tripErr)
				writeError(w, http.StatusInternalServerError, "internal_error", "Unable to load trip context")
				return
			}
			items := []domain.Trip{trip}
			enrichAndRisk(ctx, items, flights)
			tripContext := assistant.BuildTripContext(items[0])
			answer, err = service.AskGrounded(ctx, input.Question, tripContext)
			grounded = true
		} else {
			answer, err = service.Ask(ctx, input.Question)
		}
		if err != nil {
			slog.ErrorContext(r.Context(), "assistant request", "error", err)
			writeAssistantError(w, err, "assistant_error", "Assistant is temporarily unavailable")
			return
		}
		writeJSON(w, 200, domain.AssistantResponse{
			Answer:   answer.Text,
			Model:    answer.Model,
			TripID:   input.TripID,
			Grounded: grounded,
		})
	}
}

func eventStream(hub *events.Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeError(w, 500, "stream_unsupported", "Streaming is unavailable")
			return
		}
		account, ok := accounts.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")

		var events <-chan []byte
		if hub != nil {
			ch := hub.Subscribe(account.ID)
			defer hub.Unsubscribe(account.ID, ch)
			events = ch
		}

		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		_, _ = w.Write([]byte("event: ready\ndata: {\"status\":\"connected\"}\n\n"))
		flusher.Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case frame, open := <-events:
				if !open {
					return
				}
				if _, err := w.Write(frame); err != nil {
					return
				}
				flusher.Flush()
			case now := <-ticker.C:
				_, _ = w.Write([]byte("event: heartbeat\ndata: {\"at\":\"" + now.UTC().Format(time.RFC3339) + "\"}\n\n"))
				flusher.Flush()
			}
		}
	}
}

func resolveAccount(store accounts.Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, ok := auth.PrincipalFromContext(r.Context())
			if !ok || store == nil {
				writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
				return
			}
			account, err := store.Resolve(r.Context(), accounts.Identity{
				Issuer:  principal.Issuer,
				Subject: principal.Subject,
			})
			if errors.Is(err, accounts.ErrInvalidIdentity) {
				writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
				return
			}
			if err != nil {
				slog.ErrorContext(r.Context(), "resolve account", "error", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "Unable to resolve the account")
				return
			}
			if principal.Email != "" {
				if synced, syncErr := store.SyncEmail(r.Context(), account.ID, principal.Email); syncErr == nil {
					account = synced
				}
			}
			next.ServeHTTP(w, r.WithContext(accounts.WithAccount(r.Context(), account)))
		})
	}
}

func bearerAuth(verifier auth.Verifier, patStore pats.Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawToken, ok := bearerToken(r.Header.Get("Authorization"))
			if !ok {
				writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
				return
			}
			if pats.IsPAT(rawToken) {
				if patStore == nil {
					writeError(w, http.StatusUnauthorized, "unauthorized", "Personal access tokens are not enabled")
					return
				}
				// A refresh token is not a credential for this API. Rejecting
				// it on shape keeps it from reaching a database lookup at all.
				if kind, _ := pats.KindFromToken(rawToken); kind == pats.KindOAuthRefresh {
					writeError(w, http.StatusUnauthorized, "unauthorized", "A refresh token cannot be used as a bearer token")
					return
				}
				identity, err := patStore.Authenticate(r.Context(), rawToken)
				if err != nil {
					if !errors.Is(err, pats.ErrInvalid) {
						slog.ErrorContext(r.Context(), "authenticate pat", "error", err)
					}
					writeError(w, http.StatusUnauthorized, "unauthorized", "The access token is invalid, revoked, or expired")
					return
				}
				principal := auth.Principal{Issuer: identity.Issuer, Subject: identity.Subject}
				if identity.Kind == pats.KindOAuthAccess {
					principal.Method = auth.MethodOAuth
					principal.Scopes = oauth.ScopeList(identity.Scope)
				} else {
					principal.Method = auth.MethodPAT
				}
				next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
				return
			}
			if verifier == nil {
				writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
				return
			}
			principal, err := verifier.Verify(r.Context(), rawToken)
			if err != nil {
				writeError(w, http.StatusUnauthorized, "unauthorized", "A valid identity token is required")
				return
			}
			principal.Method = auth.MethodOIDC
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
		})
	}
}

func bearerToken(header string) (string, bool) {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return "", false
	}
	return parts[1], true
}

var (
	flightNumberPattern = regexp.MustCompile(`^[A-Z0-9]{2,3}[0-9]{1,4}[A-Z]?$`)
	iataAirportPattern  = regexp.MustCompile(`^[A-Z]{3}$`)
)

func normalizeTrip(input *domain.CreateTrip) error {
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" || len(input.Name) > 120 {
		return errors.New("name must contain 1 to 120 characters")
	}
	if len(input.Segments) > 20 {
		return errors.New("a trip may contain at most 20 segments")
	}
	for index := range input.Segments {
		segment := &input.Segments[index]
		segment.FlightNumber = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(segment.FlightNumber), " ", ""))
		if !flightNumberPattern.MatchString(segment.FlightNumber) {
			return errors.New("every segment must use an IATA flight number such as TP1363")
		}
		segment.DepartureIATA = strings.ToUpper(strings.TrimSpace(segment.DepartureIATA))
		if segment.DepartureIATA != "" && !iataAirportPattern.MatchString(segment.DepartureIATA) {
			return errors.New("departure airports must use a three-letter IATA code such as LIS")
		}
		segment.ArrivalIATA = strings.ToUpper(strings.TrimSpace(segment.ArrivalIATA))
		if segment.ArrivalIATA != "" && !iataAirportPattern.MatchString(segment.ArrivalIATA) {
			return errors.New("arrival airports must use a three-letter IATA code such as LHR")
		}
		if !segment.DepartsAt.IsZero() && !segment.ArrivesAt.IsZero() && !segment.ArrivesAt.After(segment.DepartsAt) {
			return errors.New("a segment must arrive after it departs")
		}
		segment.BookingReference = strings.ToUpper(strings.TrimSpace(segment.BookingReference))
		if len(segment.BookingReference) > 32 {
			return errors.New("booking references may contain at most 32 characters")
		}
		segment.Notes = strings.TrimSpace(segment.Notes)
		if len(segment.Notes) > 500 {
			return errors.New("segment notes may contain at most 500 characters")
		}
	}
	return nil
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, 400, "invalid_json", "Request body must be valid JSON")
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_json", "Request body must contain one JSON object")
		return errors.New("request body contains multiple JSON values")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// writeAssistantError separates "every provider is out of credit or rate
// limited" from a one-off failure. The first is worth retrying shortly; the
// second is not. 402 is already the quota gate's code, so exhaustion uses 503.
func writeAssistantError(w http.ResponseWriter, err error, code, generic string) {
	var exhausted *assistant.Exhausted
	if errors.As(err, &exhausted) && exhausted.NoCredit {
		writeError(w, http.StatusServiceUnavailable, "assistant_exhausted",
			"All AI providers are busy or out of credit. Please try again shortly.")
		return
	}
	writeError(w, http.StatusBadGateway, code, generic)
}
