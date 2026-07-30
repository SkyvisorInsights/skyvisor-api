package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestCreateTrustShareRequiresBusiness(t *testing.T) {
	t.Parallel()
	router := testRouter()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, authenticatedRequest(
		http.MethodPost, "/v1/operations/trust/share", `{"include_financials":false}`, "alice-token",
	))
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402; body %s", rec.Code, rec.Body.String())
	}
}

func TestCreateTrustShareRejectsTTLAboveMax(t *testing.T) {
	t.Parallel()
	router := testRouter()

	upgrade := httptest.NewRecorder()
	router.ServeHTTP(upgrade, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-business", "", "alice-token"))
	if upgrade.Code != http.StatusOK {
		t.Fatalf("business upgrade status = %d body=%s", upgrade.Code, upgrade.Body.String())
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, authenticatedRequest(
		http.MethodPost, "/v1/operations/trust/share", `{"ttl_hours":721}`, "alice-token",
	))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 rather than a silent clamp; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "invalid_ttl_hours") {
		t.Errorf("body = %s, want invalid_ttl_hours code", rec.Body.String())
	}
}

func TestCreateTrustShareRejectsNegativeTTL(t *testing.T) {
	t.Parallel()
	router := testRouter()

	upgrade := httptest.NewRecorder()
	router.ServeHTTP(upgrade, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-business", "", "alice-token"))
	if upgrade.Code != http.StatusOK {
		t.Fatalf("business upgrade status = %d body=%s", upgrade.Code, upgrade.Body.String())
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, authenticatedRequest(
		http.MethodPost, "/v1/operations/trust/share", `{"ttl_hours":-1}`, "alice-token",
	))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body.String())
	}
}

func TestCreateTrustShareEmptyBodyUsesDefaults(t *testing.T) {
	t.Parallel()
	router := testRouter()

	upgrade := httptest.NewRecorder()
	router.ServeHTTP(upgrade, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-business", "", "alice-token"))
	if upgrade.Code != http.StatusOK {
		t.Fatalf("business upgrade status = %d body=%s", upgrade.Code, upgrade.Body.String())
	}

	rec := httptest.NewRecorder()
	req := authenticatedRequest(http.MethodPost, "/v1/operations/trust/share", "", "alice-token")
	req.Body = http.NoBody
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 for empty body defaults; body %s", rec.Code, rec.Body.String())
	}
	var link domain.TrustShareLink
	if err := json.Unmarshal(rec.Body.Bytes(), &link); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if link.Token == "" {
		t.Fatalf("expected token, got %#v", link)
	}
}

func TestPublicTrustShareSetsNoIndexHeaders(t *testing.T) {
	t.Parallel()
	router := testRouter()

	upgrade := httptest.NewRecorder()
	router.ServeHTTP(upgrade, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-business", "", "alice-token"))
	if upgrade.Code != http.StatusOK {
		t.Fatalf("business upgrade status = %d body=%s", upgrade.Code, upgrade.Body.String())
	}

	created := httptest.NewRecorder()
	router.ServeHTTP(created, authenticatedRequest(
		http.MethodPost, "/v1/operations/trust/share", `{"include_financials":false}`, "alice-token",
	))
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", created.Code, created.Body.String())
	}
	var link domain.TrustShareLink
	if err := json.Unmarshal(created.Body.Bytes(), &link); err != nil {
		t.Fatalf("decode: %v", err)
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/public/trust-shares/"+link.Token, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("public = %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Robots-Tag"); got != "noindex, nofollow" {
		t.Errorf("X-Robots-Tag = %q, want \"noindex, nofollow\"; without it customer reports get search-indexed", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if body := rec.Body.String(); strings.Contains(body, "avoided_cost_minor") {
		t.Errorf("redacted report leaked money: %s", body)
	}
}

func TestPublicTrustShareUnknownTokenIsIndistinguishable(t *testing.T) {
	t.Parallel()
	router := testRouter()

	upgrade := httptest.NewRecorder()
	router.ServeHTTP(upgrade, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-business", "", "alice-token"))
	if upgrade.Code != http.StatusOK {
		t.Fatalf("business upgrade status = %d body=%s", upgrade.Code, upgrade.Body.String())
	}

	created := httptest.NewRecorder()
	router.ServeHTTP(created, authenticatedRequest(
		http.MethodPost, "/v1/operations/trust/share", `{}`, "alice-token",
	))
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", created.Code, created.Body.String())
	}
	var link domain.TrustShareLink
	if err := json.Unmarshal(created.Body.Bytes(), &link); err != nil {
		t.Fatalf("decode: %v", err)
	}
	revoke := httptest.NewRecorder()
	router.ServeHTTP(revoke, authenticatedRequest(http.MethodDelete, "/v1/trust-shares/"+link.Token, "", "alice-token"))
	if revoke.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d %s", revoke.Code, revoke.Body.String())
	}

	revoked := httptest.NewRecorder()
	router.ServeHTTP(revoked, httptest.NewRequest(http.MethodGet, "/public/trust-shares/"+link.Token, nil))
	unknown := httptest.NewRecorder()
	router.ServeHTTP(unknown, httptest.NewRequest(http.MethodGet, "/public/trust-shares/does-not-exist", nil))

	if revoked.Code != unknown.Code {
		t.Errorf("status revoked=%d unknown=%d, want identical", revoked.Code, unknown.Code)
	}
	if revoked.Body.String() != unknown.Body.String() {
		t.Errorf("body revoked=%q unknown=%q, want identical so tokens cannot be enumerated", revoked.Body.String(), unknown.Body.String())
	}
}

func TestPublicTrustShareSetsNoIndexHeadersEvenOnMiss(t *testing.T) {
	t.Parallel()
	router := testRouter()

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/public/trust-shares/does-not-exist", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Robots-Tag"); got != "noindex, nofollow" {
		t.Errorf("X-Robots-Tag = %q, want \"noindex, nofollow\" even on the miss path", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store even on the miss path", got)
	}
}

func TestRevokeTrustShareCrossAccountIsNotFound(t *testing.T) {
	t.Parallel()
	router := testRouter()

	upgradeAlice := httptest.NewRecorder()
	router.ServeHTTP(upgradeAlice, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-business", "", "alice-token"))
	if upgradeAlice.Code != http.StatusOK {
		t.Fatalf("alice business upgrade status = %d body=%s", upgradeAlice.Code, upgradeAlice.Body.String())
	}
	upgradeBob := httptest.NewRecorder()
	router.ServeHTTP(upgradeBob, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-business", "", "bob-token"))
	if upgradeBob.Code != http.StatusOK {
		t.Fatalf("bob business upgrade status = %d body=%s", upgradeBob.Code, upgradeBob.Body.String())
	}

	created := httptest.NewRecorder()
	router.ServeHTTP(created, authenticatedRequest(
		http.MethodPost, "/v1/operations/trust/share", `{}`, "alice-token",
	))
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", created.Code, created.Body.String())
	}
	var link domain.TrustShareLink
	if err := json.Unmarshal(created.Body.Bytes(), &link); err != nil {
		t.Fatalf("decode: %v", err)
	}

	bobRevoke := httptest.NewRecorder()
	router.ServeHTTP(bobRevoke, authenticatedRequest(http.MethodDelete, "/v1/trust-shares/"+link.Token, "", "bob-token"))
	if bobRevoke.Code != http.StatusNotFound {
		t.Fatalf("cross-account revoke = %d %s, want 404", bobRevoke.Code, bobRevoke.Body.String())
	}
}

func TestListTrustSharesIsAccountScoped(t *testing.T) {
	t.Parallel()
	router := testRouter()

	upgrade := httptest.NewRecorder()
	router.ServeHTTP(upgrade, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-business", "", "alice-token"))
	if upgrade.Code != http.StatusOK {
		t.Fatalf("business upgrade status = %d body=%s", upgrade.Code, upgrade.Body.String())
	}

	created := httptest.NewRecorder()
	router.ServeHTTP(created, authenticatedRequest(
		http.MethodPost, "/v1/operations/trust/share", `{}`, "alice-token",
	))
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", created.Code, created.Body.String())
	}

	aliceList := httptest.NewRecorder()
	router.ServeHTTP(aliceList, authenticatedRequest(http.MethodGet, "/v1/operations/trust/shares", "", "alice-token"))
	if aliceList.Code != http.StatusOK {
		t.Fatalf("alice list = %d %s", aliceList.Code, aliceList.Body.String())
	}
	var alicePayload struct {
		Data []domain.TrustShareLink `json:"data"`
	}
	if err := json.Unmarshal(aliceList.Body.Bytes(), &alicePayload); err != nil {
		t.Fatalf("decode alice list: %v", err)
	}
	if len(alicePayload.Data) != 1 {
		t.Fatalf("alice trust share count = %d, want 1", len(alicePayload.Data))
	}

	// Bob is on the free plan and has never created a trust share; listing
	// requires Business, so this should be gated rather than empty-but-ok.
	bobList := httptest.NewRecorder()
	router.ServeHTTP(bobList, authenticatedRequest(http.MethodGet, "/v1/operations/trust/shares", "", "bob-token"))
	if bobList.Code != http.StatusPaymentRequired {
		t.Fatalf("bob list = %d, want 402", bobList.Code)
	}
}
