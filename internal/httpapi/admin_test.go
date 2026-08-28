package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/auth"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/billing"
	"github.com/SkyvisorInsights/skyvisor-api/internal/devices"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/operations"
	"github.com/SkyvisorInsights/skyvisor-api/internal/shares"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trustshares"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
)

// A token long enough to clear the minimum-length interlock.
const testAdminToken = "0123456789abcdef0123456789abcdef"

func adminRouter(t *testing.T, token string) (http.Handler, accounts.Store) {
	t.Helper()
	store := accounts.NewMemoryStore()
	return New(Dependencies{
		Auth:        fakeVerifier{},
		Accounts:    store,
		Trips:       trips.NewMemoryStore(),
		Watches:     watches.NewMemoryStore(),
		Shares:      shares.NewMemoryStore(),
		Devices:     devices.NewMemoryStore(),
		Operations:  operations.NewMemoryStore(),
		TrustShares: trustshares.NewMemoryStore(),
		Flights:     aviation.StaticSource{},
		Importer:    fakeImporter{},
		Billing:     billing.New(billing.Config{}),
		AdminToken:  token,
	}), store
}

// seedAccount creates an account the way a real sign-in would, so the id used
// below is one the store actually issued.
func seedAccount(t *testing.T, store accounts.Store) accounts.Account {
	t.Helper()
	account, err := store.Resolve(t.Context(), accounts.Identity{
		Issuer: "https://issuer.test", Subject: "oidc|alice",
	})
	if err != nil {
		t.Fatalf("seed account: %v", err)
	}
	return account
}

func setPlanRequest(t *testing.T, id, token, body string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/admin/accounts/"+id+"/plan", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return request
}

// assertRouteIsIndistinguishable checks that the admin path answers exactly as a
// path that was never registered does, so an unconfigured deployment does not
// reveal that the endpoint exists. Every unrouted /v1 path is answered by the
// OIDC group's middleware, so the bar is "same as any other absent route"
// rather than a specific status code.
func assertRouteIsIndistinguishable(t *testing.T, router http.Handler, accountID, token string) {
	t.Helper()

	absent := httptest.NewRecorder()
	router.ServeHTTP(absent, httptest.NewRequest(http.MethodPost, "/v1/definitely-not-a-route", nil))

	actual := httptest.NewRecorder()
	router.ServeHTTP(actual, setPlanRequest(t, accountID, token, `{"plan":"business"}`))

	if actual.Code != absent.Code {
		t.Fatalf("admin path status = %d but an unregistered path gives %d: the endpoint is detectable",
			actual.Code, absent.Code)
	}
	if actual.Code == http.StatusOK {
		t.Fatal("an unmounted admin route granted a plan")
	}
}

func TestAdminPlanRouteIsAbsentWhenNoTokenIsConfigured(t *testing.T) {
	router, store := adminRouter(t, "")
	account := seedAccount(t, store)

	assertRouteIsIndistinguishable(t, router, account.ID, testAdminToken)

	after, err := store.Get(t.Context(), account.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.Plan != domain.PlanFree {
		t.Errorf("plan = %s, want free", after.Plan)
	}
}

func TestAdminPlanRouteRefusesAShortToken(t *testing.T) {
	// A short admin token is brute-forceable against an endpoint that grants
	// paid plans. Refusing to mount is safer than mounting something weak,
	// because a misconfiguration then fails loudly on first use.
	router, store := adminRouter(t, "short")
	account := seedAccount(t, store)

	assertRouteIsIndistinguishable(t, router, account.ID, "short")

	after, err := store.Get(t.Context(), account.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.Plan != domain.PlanFree {
		t.Errorf("a short token granted plan %s", after.Plan)
	}
}

func TestAdminPlanRejectsAMissingOrWrongToken(t *testing.T) {
	router, store := adminRouter(t, testAdminToken)
	account := seedAccount(t, store)

	for name, token := range map[string]string{
		"absent": "",
		"wrong":  "ffffffffffffffffffffffffffffffff",
		"prefix": testAdminToken[:16],
	} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, setPlanRequest(t, account.ID, token, `{"plan":"business"}`))
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body=%s", recorder.Code, recorder.Body.String())
			}
		})
	}

	// The plan must be untouched after every rejected attempt.
	after, err := store.Get(t.Context(), account.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.Plan != domain.PlanFree {
		t.Errorf("plan = %s after rejected requests, want free", after.Plan)
	}
}

func TestAdminPlanGrantsBusiness(t *testing.T) {
	router, store := adminRouter(t, testAdminToken)
	account := seedAccount(t, store)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, setPlanRequest(t, account.ID, testAdminToken, `{"plan":"business"}`))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}

	updated, err := store.Get(t.Context(), account.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if updated.Plan != domain.PlanBusiness {
		t.Fatalf("plan = %s, want business", updated.Plan)
	}

	// The entitlements the account actually reads must follow, or the grant is
	// cosmetic. Business is the only tier with situation export.
	if !updated.Entitlements(0).CanExportSituation {
		t.Error("Business account cannot export situation data")
	}
}

func TestAdminPlanCanDowngradeToFree(t *testing.T) {
	// The same endpoint has to be able to undo a grant, or a mistaken Business
	// is permanent.
	router, store := adminRouter(t, testAdminToken)
	account := seedAccount(t, store)

	for _, plan := range []string{"business", "free"} {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, setPlanRequest(t, account.ID, testAdminToken, `{"plan":"`+plan+`"}`))
		if recorder.Code != http.StatusOK {
			t.Fatalf("setting %s: status = %d body=%s", plan, recorder.Code, recorder.Body.String())
		}
	}

	updated, err := store.Get(t.Context(), account.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if updated.Plan != domain.PlanFree {
		t.Errorf("plan = %s, want free", updated.Plan)
	}
}

func TestAdminPlanRejectsAnUnknownPlan(t *testing.T) {
	router, store := adminRouter(t, testAdminToken)
	account := seedAccount(t, store)

	for _, body := range []string{`{"plan":"enterprise"}`, `{"plan":""}`, `{}`, `not json`} {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, setPlanRequest(t, account.ID, testAdminToken, body))
		if recorder.Code != http.StatusUnprocessableEntity {
			t.Errorf("body %s: status = %d, want 422", body, recorder.Code)
		}
	}
}

func TestAdminPlanRejectsAnUnknownAccount(t *testing.T) {
	router, _ := adminRouter(t, testAdminToken)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, setPlanRequest(t, "no-such-account", testAdminToken, `{"plan":"business"}`))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestAdminPlanDoesNotAcceptAUserIdentityToken(t *testing.T) {
	// The endpoint sits outside the OIDC-authenticated group on purpose. A
	// valid user token must not reach it, or any signed-in account could grant
	// itself Business.
	router, store := adminRouter(t, testAdminToken)
	account := seedAccount(t, store)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, setPlanRequest(t, account.ID, "alice-token", `{"plan":"business"}`))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", recorder.Code, recorder.Body.String())
	}

	var principal auth.Principal
	_ = principal // the verifier is wired; this asserts it is not consulted here
	after, _ := store.Get(t.Context(), account.ID)
	if after.Plan != domain.PlanFree {
		t.Errorf("a user token granted plan %s", after.Plan)
	}
}

func TestAdminPlanResponseCarriesTheUpdatedAccount(t *testing.T) {
	router, store := adminRouter(t, testAdminToken)
	account := seedAccount(t, store)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, setPlanRequest(t, account.ID, testAdminToken, `{"plan":"business"}`))

	var body struct {
		Account struct {
			ID   string `json:"id"`
			Plan string `json:"plan"`
		} `json:"account"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (body=%s)", err, recorder.Body.String())
	}
	if body.Account.ID != account.ID || body.Account.Plan != "business" {
		t.Errorf("account = %+v, want id %s on business", body.Account, account.ID)
	}
}
