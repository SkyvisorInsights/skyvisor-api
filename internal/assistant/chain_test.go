package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// stubProvider is an OpenAI-compatible server that returns a fixed status and
// counts the requests it received, so tests can assert an entry was skipped
// rather than merely failing.
type stubProvider struct {
	server *httptest.Server
	calls  atomic.Int32
}

func newStub(t *testing.T, status int, body string) *stubProvider {
	t.Helper()
	stub := &stubProvider{}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.calls.Add(1)
		if status >= 400 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": body}}},
		})
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func entryFor(t *testing.T, stub *stubProvider, provider, model string, free bool) ChainEntry {
	t.Helper()
	client, err := NewOpenAICompatibleAs(provider, stub.server.URL, "test-key", model)
	if err != nil {
		t.Fatalf("NewOpenAICompatibleAs() error = %v", err)
	}
	return ChainEntry{Provider: provider, Model: model, Free: free, Service: client, Importer: client}
}

func TestChainFallsThroughOnNoCredit(t *testing.T) {
	t.Parallel()
	broke := newStub(t, http.StatusPaymentRequired, `{"error":"insufficient credits"}`)
	good := newStub(t, http.StatusOK, "Leave two hours early.")

	chain := NewChain([]ChainEntry{
		entryFor(t, broke, "openrouter", "paid/model", false),
		entryFor(t, good, "openrouter-free", "free/model:free", true),
	}, time.Minute, true)

	answer, err := chain.Ask(WithPlan(context.Background(), domain.PlanPro), "when should I leave?")
	if err != nil {
		t.Fatalf("Ask() error = %v", err)
	}
	if broke.calls.Load() != 1 {
		t.Fatalf("head entry called %d times, want 1", broke.calls.Load())
	}
	if answer.Text != "Leave two hours early." {
		t.Fatalf("Ask() text = %q", answer.Text)
	}
	if answer.Model != "free/model:free" {
		t.Fatalf("Ask() model = %q, want the entry that actually answered", answer.Model)
	}
}

func TestChainCoolsDownRateLimitedEntry(t *testing.T) {
	t.Parallel()
	limited := newStub(t, http.StatusTooManyRequests, "slow down")
	good := newStub(t, http.StatusOK, "ok")

	chain := NewChain([]ChainEntry{
		entryFor(t, limited, "openrouter", "paid/model", false),
		entryFor(t, good, "openrouter-free", "free/model:free", true),
	}, time.Minute, true)

	ctx := WithPlan(context.Background(), domain.PlanPro)
	for i := 0; i < 3; i++ {
		if _, err := chain.Ask(ctx, "hello"); err != nil {
			t.Fatalf("Ask() %d error = %v", i, err)
		}
	}
	if got := limited.calls.Load(); got != 1 {
		t.Fatalf("rate-limited entry called %d times, want 1 before cooldown holds", got)
	}
	if got := good.calls.Load(); got != 3 {
		t.Fatalf("healthy entry called %d times, want 3", got)
	}
}

func TestChainCooldownExpires(t *testing.T) {
	t.Parallel()
	limited := newStub(t, http.StatusTooManyRequests, "slow down")
	good := newStub(t, http.StatusOK, "ok")

	chain := NewChain([]ChainEntry{
		entryFor(t, limited, "openrouter", "paid/model", false),
		entryFor(t, good, "openrouter-free", "free/model:free", true),
	}, time.Minute, true)

	now := time.Now()
	chain.now = func() time.Time { return now }
	ctx := WithPlan(context.Background(), domain.PlanPro)

	if _, err := chain.Ask(ctx, "hello"); err != nil {
		t.Fatalf("Ask() error = %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := chain.Ask(ctx, "hello"); err != nil {
		t.Fatalf("Ask() after cooldown error = %v", err)
	}
	if got := limited.calls.Load(); got != 2 {
		t.Fatalf("entry called %d times, want 2 once the cooldown expired", got)
	}
}

func TestChainStopsOnMalformedRequest(t *testing.T) {
	t.Parallel()
	bad := newStub(t, http.StatusBadRequest, `{"error":"messages must not be empty"}`)
	good := newStub(t, http.StatusOK, "ok")

	chain := NewChain([]ChainEntry{
		entryFor(t, bad, "openrouter", "paid/model", false),
		entryFor(t, good, "openrouter-free", "free/model:free", true),
	}, time.Minute, true)

	if _, err := chain.Ask(WithPlan(context.Background(), domain.PlanPro), "hello"); err == nil {
		t.Fatal("Ask() expected the 400 to surface rather than fall through")
	}
	if got := good.calls.Load(); got != 0 {
		t.Fatalf("next entry called %d times; our own bad request must not burn the chain", got)
	}
}

func TestChainFallsThroughOnCapabilityRejection(t *testing.T) {
	t.Parallel()
	noJSON := newStub(t, http.StatusBadRequest, `{"error":{"message":"response_format is not supported by this model"}}`)
	good := newStub(t, http.StatusOK, `{"name":"Trip","starts_at":"","segments":[{"flight_number":"TP1363","departure_iata":"LIS","arrival_iata":"LHR","departs_at":"","arrives_at":"","booking_reference":"ABC123","notes":""}]}`)

	chain := NewChain([]ChainEntry{
		entryFor(t, noJSON, "openrouter-free", "nojson/model:free", true),
		entryFor(t, good, "openrouter-free", "json/model:free", true),
	}, time.Minute, true)

	itinerary, err := chain.ExtractItinerary(context.Background(), "Booking ABC123 TP1363 LIS-LHR")
	if err != nil {
		t.Fatalf("ExtractItinerary() error = %v", err)
	}
	if len(itinerary.Segments) != 1 {
		t.Fatalf("ExtractItinerary() = %#v", itinerary)
	}
}

func TestChainDoesNotFailoverOnCallerCancellation(t *testing.T) {
	t.Parallel()
	first := newStub(t, http.StatusOK, "ok")
	second := newStub(t, http.StatusOK, "ok")

	chain := NewChain([]ChainEntry{
		entryFor(t, first, "openrouter", "paid/model", false),
		entryFor(t, second, "openrouter-free", "free/model:free", true),
	}, time.Minute, true)

	ctx, cancel := context.WithCancel(WithPlan(context.Background(), domain.PlanPro))
	cancel()

	if _, err := chain.Ask(ctx, "hello"); err == nil {
		t.Fatal("Ask() with a cancelled context expected an error")
	}
	if got := second.calls.Load(); got != 0 {
		t.Fatalf("second entry called %d times; a departed caller must not trigger failover", got)
	}
}

func TestChainExhaustedReportsNoCredit(t *testing.T) {
	t.Parallel()
	first := newStub(t, http.StatusPaymentRequired, "no credit")
	second := newStub(t, http.StatusTooManyRequests, "slow down")

	chain := NewChain([]ChainEntry{
		entryFor(t, first, "openrouter", "paid/model", false),
		entryFor(t, second, "openrouter-free", "free/model:free", true),
	}, time.Minute, true)

	_, err := chain.Ask(WithPlan(context.Background(), domain.PlanPro), "hello")
	var exhausted *Exhausted
	if !errors.As(err, &exhausted) {
		t.Fatalf("Ask() error = %v, want *Exhausted", err)
	}
	if exhausted.Tried != 2 {
		t.Fatalf("Exhausted.Tried = %d, want 2", exhausted.Tried)
	}
	if !exhausted.NoCredit {
		t.Fatal("Exhausted.NoCredit = false; 402 and 429 are both retryable-soon")
	}
}

func TestChainExhaustedRetriesCooledEntries(t *testing.T) {
	t.Parallel()
	limited := newStub(t, http.StatusTooManyRequests, "slow down")

	chain := NewChain([]ChainEntry{
		entryFor(t, limited, "openrouter-free", "free/model:free", true),
	}, time.Hour, true)

	if _, err := chain.Ask(context.Background(), "hello"); err == nil {
		t.Fatal("Ask() expected an error")
	}
	// The only entry is now cooling. A fully-cooled chain must still attempt
	// the call rather than refuse outright.
	if _, err := chain.Ask(context.Background(), "hello"); err == nil {
		t.Fatal("Ask() expected an error")
	}
	if got := limited.calls.Load(); got != 2 {
		t.Fatalf("entry called %d times, want 2: a fully-cooled chain still tries", got)
	}
}

func TestChainFreePlanStartsOnFreeEntry(t *testing.T) {
	t.Parallel()
	paid := newStub(t, http.StatusOK, "paid answer")
	free := newStub(t, http.StatusOK, "free answer")

	entries := []ChainEntry{
		entryFor(t, paid, "openrouter", "paid/model", false),
		entryFor(t, free, "openrouter-free", "free/model:free", true),
	}

	chain := NewChain(entries, time.Minute, true)
	answer, err := chain.Ask(WithPlan(context.Background(), domain.PlanFree), "hello")
	if err != nil {
		t.Fatalf("Ask() error = %v", err)
	}
	if answer.Model != "free/model:free" {
		t.Fatalf("free plan answered by %q, want the free entry", answer.Model)
	}
	if got := paid.calls.Load(); got != 0 {
		t.Fatalf("paid entry called %d times for a free account", got)
	}

	answer, err = chain.Ask(WithPlan(context.Background(), domain.PlanPro), "hello")
	if err != nil {
		t.Fatalf("Ask() error = %v", err)
	}
	if answer.Model != "paid/model" {
		t.Fatalf("pro plan answered by %q, want the chain head", answer.Model)
	}
}

func TestChainFreePlanRoutingDisabled(t *testing.T) {
	t.Parallel()
	paid := newStub(t, http.StatusOK, "paid answer")
	free := newStub(t, http.StatusOK, "free answer")

	chain := NewChain([]ChainEntry{
		entryFor(t, paid, "openrouter", "paid/model", false),
		entryFor(t, free, "openrouter-free", "free/model:free", true),
	}, time.Minute, false)

	answer, err := chain.Ask(WithPlan(context.Background(), domain.PlanFree), "hello")
	if err != nil {
		t.Fatalf("Ask() error = %v", err)
	}
	if answer.Model != "paid/model" {
		t.Fatalf("with free routing off, answered by %q, want the head", answer.Model)
	}
}

func TestChainEmptyIsUnavailable(t *testing.T) {
	t.Parallel()
	chain := NewChain(nil, time.Minute, true)
	if _, err := chain.Ask(context.Background(), "hello"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Ask() error = %v, want ErrUnavailable", err)
	}
}

func TestChainNoItineraryDoesNotFailover(t *testing.T) {
	t.Parallel()
	// A model that correctly reports no flights must not send the request on
	// to every other provider; the handler maps this to a 422.
	empty := newStub(t, http.StatusOK, `{"name":"","starts_at":"","segments":[]}`)
	other := newStub(t, http.StatusOK, `{"name":"x","starts_at":"","segments":[]}`)

	chain := NewChain([]ChainEntry{
		entryFor(t, empty, "openrouter-free", "a/model:free", true),
		entryFor(t, other, "openrouter-free", "b/model:free", true),
	}, time.Minute, true)

	if _, err := chain.ExtractItinerary(context.Background(), "no flights here"); !errors.Is(err, ErrNoItinerary) {
		t.Fatalf("ExtractItinerary() error = %v, want ErrNoItinerary", err)
	}
	if got := other.calls.Load(); got != 0 {
		t.Fatalf("second entry called %d times for a valid empty extraction", got)
	}
}
