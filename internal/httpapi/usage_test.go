package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
	"github.com/SkyvisorInsights/skyvisor-api/internal/usage"
)

// TestMCPMeteringMetersFreeActions covers the Free plan's small action budget:
// the first actions succeed, so an agent's first write works, and the budget
// still runs out rather than being unlimited.
func TestMCPMeteringMetersFreeActions(t *testing.T) {
	t.Parallel()
	usageStore := usage.NewMemoryStore()
	router := New(Dependencies{
		Auth:     fakeVerifier{},
		Accounts: accounts.NewMemoryStore(),
		Usage:    usageStore,
		Trips:    trips.NewMemoryStore(),
		Flights: aviation.StaticSource{
			Flights: map[string]domain.Flight{
				"TP1363": {Number: "TP1363", Status: "scheduled", Airline: "TAP", DepartureIATA: "LIS", ArrivalIATA: "LHR"},
			},
		},
		Ready: func(context.Context) error { return nil },
	})

	// Bootstrap account.
	me := httptest.NewRecorder()
	router.ServeHTTP(me, authenticatedRequest(http.MethodGet, "/v1/me", "", "alice-token"))
	if me.Code != http.StatusOK {
		t.Fatalf("me = %d", me.Code)
	}

	// Guard the loop bound before using it. At a limit of zero the loop below
	// runs no iterations and the "over budget" assertion passes against the
	// very first request, so the test would still be green while Free was
	// read-only — which is exactly what happened when go.work masked a stale
	// skyvisor-go-shared pin and the API built against
	// FreeMCPDailyActionLimit = 0. Assert the premise so that fails loudly.
	if domain.FreeMCPDailyActionLimit <= 0 {
		t.Fatalf("FreeMCPDailyActionLimit = %d; Free needs a non-zero action budget for an agent's first write to succeed. A zero here usually means skyvisor-go-shared resolved to an older version than go.mod intends.",
			domain.FreeMCPDailyActionLimit)
	}

	// The Free action budget is spendable: every request up to the limit
	// succeeds, which is what makes an agent's first write work.
	for i := 0; i < domain.FreeMCPDailyActionLimit; i++ {
		allowed := httptest.NewRecorder()
		req := authenticatedRequest(http.MethodPost, "/v1/trips",
			`{"name":"X","segments":[{"flight_number":"TP1363"}]}`, "alice-token")
		req.Header.Set(domain.ClientHeaderName, domain.ClientHeaderMCP)
		router.ServeHTTP(allowed, req)
		if allowed.Code != http.StatusCreated {
			t.Fatalf("free mcp action %d = %d body=%s", i+1, allowed.Code, allowed.Body.String())
		}
	}

	// One past the budget is refused, and as a quota error rather than a 500.
	denied := httptest.NewRecorder()
	req := authenticatedRequest(http.MethodPost, "/v1/trips", `{"name":"X","segments":[{"flight_number":"TP1363"}]}`, "alice-token")
	req.Header.Set(domain.ClientHeaderName, domain.ClientHeaderMCP)
	router.ServeHTTP(denied, req)
	if denied.Code != http.StatusPaymentRequired {
		t.Fatalf("free mcp action over budget = %d body=%s", denied.Code, denied.Body.String())
	}
	if !stringsContains(denied.Body.String(), "usage_limit_reached") {
		t.Fatalf("expected usage_limit_reached, got %s", denied.Body.String())
	}

	// Free MCP read allowed.
	ok := httptest.NewRecorder()
	read := authenticatedRequest(http.MethodGet, "/v1/flights/TP1363", "", "alice-token")
	read.Header.Set(domain.ClientHeaderName, domain.ClientHeaderMCP)
	router.ServeHTTP(ok, read)
	if ok.Code != http.StatusOK {
		t.Fatalf("mcp read = %d body=%s", ok.Code, ok.Body.String())
	}

	usageResp := httptest.NewRecorder()
	router.ServeHTTP(usageResp, authenticatedRequest(http.MethodGet, "/v1/usage", "", "alice-token"))
	if usageResp.Code != http.StatusOK {
		t.Fatalf("usage = %d %s", usageResp.Code, usageResp.Body.String())
	}
	if !stringsContains(usageResp.Body.String(), `"mcp_reads":1`) {
		t.Fatalf("usage body = %s", usageResp.Body.String())
	}
}

func stringsContains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || stringIndex(s, sub) >= 0)
}

func stringIndex(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
