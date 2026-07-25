package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/billing"
	"github.com/SkyvisorInsights/skyvisor-api/internal/devices"
	"github.com/SkyvisorInsights/skyvisor-api/internal/operations"
	"github.com/SkyvisorInsights/skyvisor-api/internal/pats"
	"github.com/SkyvisorInsights/skyvisor-api/internal/shares"
	"github.com/SkyvisorInsights/skyvisor-api/internal/trips"
	"github.com/SkyvisorInsights/skyvisor-api/internal/watches"
)

func testRouterWithPATs(store pats.Store) http.Handler {
	return New(Dependencies{
		Auth:       fakeVerifier{},
		Accounts:   accounts.NewMemoryStore(),
		Trips:      trips.NewMemoryStore(),
		Watches:    watches.NewMemoryStore(),
		Shares:     shares.NewMemoryStore(),
		Devices:    devices.NewMemoryStore(),
		Operations: operations.NewMemoryStore(),
		PATs:       store,
		Importer:   fakeImporter{},
		Billing:    billing.New(billing.Config{DevMode: true}),
		Ready:      func(context.Context) error { return nil },
	})
}

func createTestPAT(t *testing.T, router http.Handler) (id, plaintext string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": "claude"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/pats", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer alice-token")
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pat: got %d body %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Token     pats.Token `json:"token"`
		Plaintext string     `json:"plaintext"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.Plaintext == "" || !pats.IsPAT(created.Plaintext) {
		t.Fatalf("plaintext missing or malformed: %q", created.Plaintext)
	}
	return created.Token.ID, created.Plaintext
}

func TestPATAuthenticatesAsOwningAccount(t *testing.T) {
	t.Parallel()
	router := testRouterWithPATs(pats.NewMemoryStore())
	_, plaintext := createTestPAT(t, router)

	// The PAT resolves to alice's account on a normal API call.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+plaintext)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("me via pat: got %d body %s", rec.Code, rec.Body.String())
	}
	var me struct {
		Identity struct {
			Subject string `json:"subject"`
		} `json:"identity"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if me.Identity.Subject != "oidc|alice" {
		t.Fatalf("pat resolved wrong identity: %q", me.Identity.Subject)
	}
}

func TestPATCannotManagePATs(t *testing.T) {
	t.Parallel()
	router := testRouterWithPATs(pats.NewMemoryStore())
	_, plaintext := createTestPAT(t, router)

	body, _ := json.Marshal(map[string]string{"name": "escalation"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/pats", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+plaintext)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("pat minting pat: want 403, got %d", rec.Code)
	}
}

func TestRevokedPATIsRejected(t *testing.T) {
	t.Parallel()
	router := testRouterWithPATs(pats.NewMemoryStore())
	id, plaintext := createTestPAT(t, router)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/v1/pats/"+id, nil)
	req.Header.Set("Authorization", "Bearer alice-token")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke pat: got %d body %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+plaintext)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked pat: want 401, got %d", rec.Code)
	}
}

func TestUnknownPATIsRejected(t *testing.T) {
	t.Parallel()
	router := testRouterWithPATs(pats.NewMemoryStore())
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	req.Header.Set("Authorization", "Bearer svr_pat_deadbeef")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown pat: want 401, got %d", rec.Code)
	}
}

func TestPATsAreAccountScoped(t *testing.T) {
	t.Parallel()
	router := testRouterWithPATs(pats.NewMemoryStore())
	id, _ := createTestPAT(t, router)

	// Bob cannot revoke alice's token.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/v1/pats/"+id, nil)
	req.Header.Set("Authorization", "Bearer bob-token")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-account revoke: want 404, got %d", rec.Code)
	}
}
