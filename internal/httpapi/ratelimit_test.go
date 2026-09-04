package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func publicRequest(target, remoteAddr string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, target, nil)
	request.RemoteAddr = remoteAddr
	return request
}

func TestPublicSharesAreRateLimitedPerIP(t *testing.T) {
	t.Parallel()
	router := newTestRouterWithRateLimit(RateLimitConfig{PublicPerMinute: 3})

	var lastCode int
	for range 5 {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, publicRequest("/public/shares/does-not-exist", "203.0.113.10:1234"))
		lastCode = response.Code
	}

	if lastCode != http.StatusTooManyRequests {
		t.Fatalf("status after exceeding the limit = %d, want 429", lastCode)
	}
}

func TestRateLimitIsPerClientNotGlobal(t *testing.T) {
	t.Parallel()
	router := newTestRouterWithRateLimit(RateLimitConfig{PublicPerMinute: 2})

	for range 4 {
		router.ServeHTTP(httptest.NewRecorder(), publicRequest("/public/shares/nope", "203.0.113.10:1234"))
	}

	// A different caller must not inherit the first caller's exhausted budget.
	response := httptest.NewRecorder()
	router.ServeHTTP(response, publicRequest("/public/shares/nope", "198.51.100.20:4321"))
	if response.Code == http.StatusTooManyRequests {
		t.Fatal("a second client was limited by the first client's requests")
	}
}

func TestHealthProbesAreNotRateLimited(t *testing.T) {
	t.Parallel()
	router := newTestRouterWithRateLimit(RateLimitConfig{PublicPerMinute: 2})

	var lastCode int
	for range 6 {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, publicRequest("/healthz", "203.0.113.10:1234"))
		lastCode = response.Code
	}

	if lastCode != http.StatusOK {
		t.Fatalf("health probe status = %d, want 200: kubelet probes must never be limited", lastCode)
	}
}

func TestRateLimitDisabledWhenUnconfigured(t *testing.T) {
	t.Parallel()
	router := testRouter()

	var lastCode int
	for range 30 {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, publicRequest("/public/shares/nope", "203.0.113.10:1234"))
		lastCode = response.Code
	}

	if lastCode == http.StatusTooManyRequests {
		t.Fatal("rate limiting applied without configuration")
	}
}
