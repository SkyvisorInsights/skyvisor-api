package integrations

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestCreateRejectsPrivateDestination(t *testing.T) {
	t.Parallel()
	service := New(NewMemoryStore(), strings.Repeat("k", 32))
	_, err := service.Create(context.Background(), "account-1", domain.CreateWebhookIntegration{
		Name: "private", URL: "https://127.0.0.1/hooks", Events: []string{"case.created"},
	})
	if err == nil {
		t.Fatal("expected private destination to be rejected")
	}
}

func TestSignedDeliveryAndAccountIsolation(t *testing.T) {
	t.Parallel()
	var signature, event string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signature = r.Header.Get("X-SkyVisor-Signature")
		event = r.Header.Get("X-SkyVisor-Event")
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload["id"] == "" {
			t.Errorf("invalid payload: %#v err=%v", payload, err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	store := NewMemoryStore()
	service := New(store, strings.Repeat("k", 32))
	service.http = server.Client()
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	item := domain.WebhookIntegration{ID: "integration-1", Name: "ops", URL: server.URL, Events: []string{"case.created"}, Enabled: true, CreatedAt: now, UpdatedAt: now}
	if _, err := store.Create(context.Background(), "account-1", item); err != nil {
		t.Fatalf("create integration: %v", err)
	}
	if _, err := service.Test(context.Background(), "account-2", item.ID); err != ErrNotFound {
		t.Fatalf("cross-account test error = %v", err)
	}
	delivery, err := service.Test(context.Background(), "account-1", item.ID)
	if err != nil {
		t.Fatalf("test delivery: %v", err)
	}
	if delivery.Status != "delivered" || !strings.HasPrefix(signature, "sha256=") || event != "integration.test" {
		t.Fatalf("delivery=%+v signature=%q event=%q", delivery, signature, event)
	}
}
