package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/usage"
)

func TestMCPMeteringBlocksFreeActions(t *testing.T) {
	t.Parallel()
	usageStore := usage.NewMemoryStore()
	router := New(Dependencies{
		Auth:     fakeVerifier{},
		Accounts: accounts.NewMemoryStore(),
		Usage:    usageStore,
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

	// Free MCP action (create trip) → 402
	denied := httptest.NewRecorder()
	req := authenticatedRequest(http.MethodPost, "/v1/trips", `{"name":"X","segments":[{"flight_number":"TP1363"}]}`, "alice-token")
	req.Header.Set(domain.ClientHeaderName, domain.ClientHeaderMCP)
	router.ServeHTTP(denied, req)
	if denied.Code != http.StatusPaymentRequired {
		t.Fatalf("free mcp action = %d body=%s", denied.Code, denied.Body.String())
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
