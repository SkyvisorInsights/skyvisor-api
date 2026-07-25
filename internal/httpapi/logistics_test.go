package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/billing"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/teams"
)

func TestLogisticsRequiresBusiness(t *testing.T) {
	t.Parallel()
	router := testRouter()
	denied := httptest.NewRecorder()
	router.ServeHTTP(denied, authenticatedRequest(http.MethodGet, "/v1/logistics/overview?airline=FX", "", "alice-token"))
	if denied.Code != http.StatusPaymentRequired {
		t.Fatalf("free logistics status = %d body=%s", denied.Code, denied.Body.String())
	}
}

func TestBusinessLogisticsAndTeam(t *testing.T) {
	t.Parallel()
	accountStore := accounts.NewMemoryStore()
	teamStore := teams.NewMemoryStore()
	delay := 40
	router := New(Dependencies{
		Auth:     fakeVerifier{},
		Accounts: accountStore,
		Teams:    teamStore,
		Billing:  billing.New(billing.Config{DevMode: true}),
		Flights: aviation.StaticSource{
			Flights: map[string]domain.Flight{
				"FX100": {
					Number: "FX100", Status: "active", Airline: "FedEx",
					DepartureIATA: "MEM", ArrivalIATA: "CDG", DepartureDelayMinutes: &delay,
				},
			},
		},
		Ready: func(context.Context) error { return nil },
	})

	// Resolve account via /v1/me first so middleware creates it.
	me := httptest.NewRecorder()
	router.ServeHTTP(me, authenticatedRequest(http.MethodGet, "/v1/me", "", "alice-token"))
	if me.Code != http.StatusOK {
		t.Fatalf("me = %d %s", me.Code, me.Body.String())
	}

	biz := httptest.NewRecorder()
	router.ServeHTTP(biz, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-business", "", "alice-token"))
	if biz.Code != http.StatusOK {
		t.Fatalf("activate business = %d %s", biz.Code, biz.Body.String())
	}

	overview := httptest.NewRecorder()
	router.ServeHTTP(overview, authenticatedRequest(http.MethodGet, "/v1/logistics/overview?airline=FX", "", "alice-token"))
	if overview.Code != http.StatusOK {
		t.Fatalf("logistics = %d %s", overview.Code, overview.Body.String())
	}

	create := httptest.NewRecorder()
	router.ServeHTTP(create, authenticatedRequest(http.MethodPost, "/v1/team", `{"name":"Ops"}`, "alice-token"))
	if create.Code != http.StatusCreated {
		t.Fatalf("create team = %d %s", create.Code, create.Body.String())
	}
	var team domain.Team
	if err := json.Unmarshal(create.Body.Bytes(), &team); err != nil || team.InviteCode == "" {
		t.Fatalf("team = %#v err=%v", team, err)
	}

	// Bob joins with invite.
	bobMe := httptest.NewRecorder()
	router.ServeHTTP(bobMe, authenticatedRequest(http.MethodGet, "/v1/me", "", "bob-token"))
	if bobMe.Code != http.StatusOK {
		t.Fatalf("bob me = %d", bobMe.Code)
	}
	join := httptest.NewRecorder()
	router.ServeHTTP(join, authenticatedRequest(http.MethodPost, "/v1/team/join", `{"invite_code":"`+team.InviteCode+`"}`, "bob-token"))
	if join.Code != http.StatusOK {
		t.Fatalf("join = %d %s", join.Code, join.Body.String())
	}
}
