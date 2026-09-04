package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsEndpointIsServed(t *testing.T) {
	t.Parallel()
	router := testRouter()

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	if !strings.Contains(response.Body.String(), "# HELP") {
		t.Fatal("body is not a Prometheus exposition: no # HELP line")
	}
}

func TestMetricsEndpointNeedsNoAuthentication(t *testing.T) {
	t.Parallel()
	router := testRouter()

	// Every /v1 path answers 401 without a token; /metrics is scraped in-cluster
	// by Alloy, which presents none.
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code == http.StatusUnauthorized {
		t.Fatal("metrics endpoint requires authentication; the scraper cannot supply one")
	}
}

func TestRequestsAreCountedByRoutePattern(t *testing.T) {
	t.Parallel()
	router := testRouter()

	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := response.Body.String()

	if !strings.Contains(body, "skyvisor_http_requests_total") {
		t.Fatal("no skyvisor_http_requests_total metric")
	}
	if !strings.Contains(body, `route="/healthz"`) {
		t.Fatalf("requests are not labelled by route pattern:\n%s", body)
	}
}

func TestMetricsLabelUnmatchedRoutesWithoutLeakingPaths(t *testing.T) {
	t.Parallel()
	router := testRouter()

	// An unrouted path must not become its own label, or a scanner probing
	// random URLs would grow the metric cardinality without limit.
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/definitely-not-a-route-a1b2c3", nil))

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if strings.Contains(response.Body.String(), "definitely-not-a-route-a1b2c3") {
		t.Fatal("unmatched request path leaked into a metric label")
	}
}
