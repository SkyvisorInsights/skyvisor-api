package httpapi

import (
	"net/http"
	"time"

	"github.com/go-chi/httprate"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
)

// RateLimitConfig bounds request rates. A zero field disables that limiter, so
// an unconfigured deployment behaves exactly as before.
type RateLimitConfig struct {
	// PublicPerMinute limits unauthenticated routes per client IP. These reach
	// Postgres and the metered upstream flight provider without a credential,
	// so a loop against a leaked share token burns the provider quota.
	PublicPerMinute int
	// OAuthRegisterPerMinute limits dynamic client registration per IP. It is
	// the only unauthenticated endpoint that writes, and every call creates a
	// durable row, so it is budgeted well below the public read routes.
	OAuthRegisterPerMinute int
	// AuthenticatedPerMinute limits /v1 per account rather than per IP, so
	// several users behind one corporate address do not share a budget.
	AuthenticatedPerMinute int
}

func limitByIP(perMinute int) func(http.Handler) http.Handler {
	if perMinute <= 0 {
		return passthrough
	}
	return httprate.Limit(
		perMinute,
		time.Minute,
		httprate.WithKeyFuncs(httprate.KeyByRealIP),
		httprate.WithLimitHandler(writeRateLimited),
	)
}

// limitByAccount keys on the authenticated account, falling back to the client
// IP before identity is resolved.
func limitByAccount(perMinute int) func(http.Handler) http.Handler {
	if perMinute <= 0 {
		return passthrough
	}
	return httprate.Limit(
		perMinute,
		time.Minute,
		httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
			if account, ok := accounts.FromContext(r.Context()); ok {
				return "account:" + account.ID, nil
			}
			return httprate.KeyByRealIP(r)
		}),
		httprate.WithLimitHandler(writeRateLimited),
	)
}

func passthrough(next http.Handler) http.Handler { return next }

// skipSSE exempts the event stream from a limiter. One SSE subscriber holds a
// single long-lived request open rather than issuing many, so counting it
// against a per-minute budget measures the wrong thing.
func skipSSE(limiter func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		limited := limiter(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/events" {
				next.ServeHTTP(w, r)
				return
			}
			limited.ServeHTTP(w, r)
		})
	}
}

func writeRateLimited(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Try again shortly.")
}
