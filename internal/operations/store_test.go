package operations

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestMemoryStoreDecisionLifecycleAndTrust(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryStore()
	now := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	actor := Actor{ID: "account-1", Type: "human"}

	item, err := store.CreateCase(ctx, "account-1", actor, domain.CreateOperationalCase{
		Kind: "shipment", Reference: "AWB-123", Title: "Cold-chain handoff", FlightNumbers: []string{"tp123"},
		FailureCostMinor: 250000, SLACurrency: "eur",
	})
	if err != nil {
		t.Fatalf("create case: %v", err)
	}
	probability, confidence := 0.82, 0.76
	decision, err := store.CreateDecision(ctx, "account-1", item.ID, actor, domain.CreateDecisionRecord{
		SignalType: "late_inbound", SignalSource: "aviationstack", SignalObservedAt: now.Add(-47 * time.Minute),
		PredictionType: "handoff_failure", PredictedProbability: &probability, Confidence: &confidence,
		ScopeAirport: "lis", ScopeAirline: "tp", ScopeRoute: "lis-jfk",
		RecommendationType: "reroute", Recommendation: "Move to approved alternative", ProposedAction: "Rebook handoff", ApprovalRequired: true,
	})
	if err != nil {
		t.Fatalf("create decision: %v", err)
	}
	if _, err := store.RecordAction(ctx, "account-1", item.ID, decision.ID, actor, domain.RecordDecisionAction{Decision: "executed"}); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("execute without approval error = %v", err)
	}
	if _, err := store.RecordAction(ctx, "account-1", item.ID, decision.ID, actor, domain.RecordDecisionAction{Decision: "approved"}); err != nil {
		t.Fatalf("approve decision: %v", err)
	}
	now = now.Add(time.Minute)
	if _, err := store.RecordAction(ctx, "account-1", item.ID, decision.ID, actor, domain.RecordDecisionAction{Decision: "executed", ActionTaken: "Booked LH alternative"}); err != nil {
		t.Fatalf("execute decision: %v", err)
	}
	now = now.Add(time.Minute)
	if _, err := store.RecordOutcome(ctx, "account-1", item.ID, decision.ID, actor, domain.RecordDecisionOutcome{
		PredictionResult: "occurred", ActionResult: "succeeded", AvoidedCostMinor: 125000,
	}); err != nil {
		t.Fatalf("record outcome: %v", err)
	}

	detail, err := store.GetCase(ctx, "account-1", item.ID)
	if err != nil {
		t.Fatalf("get case: %v", err)
	}
	if len(detail.Decisions) != 1 || len(detail.Audit) != 5 {
		t.Fatalf("detail decisions/audit = %d/%d, want 1/5", len(detail.Decisions), len(detail.Audit))
	}
	metrics, err := store.TrustMetrics(ctx, "account-1")
	if err != nil {
		t.Fatalf("trust metrics: %v", err)
	}
	if metrics.Precision != 1 || metrics.ActionSuccessRate != 1 || metrics.AvoidedCostMinor != 125000 || metrics.MedianLeadTimeMinutes != 49 {
		t.Fatalf("unexpected trust metrics: %+v", metrics)
	}
	if len(metrics.Breakdowns) != 3 {
		t.Fatalf("breakdowns = %d, want 3", len(metrics.Breakdowns))
	}
}

func TestMemoryStoreEnforcesAccountIsolation(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	item, err := store.CreateCase(context.Background(), "account-1", Actor{ID: "account-1", Type: "human"}, domain.CreateOperationalCase{
		Kind: "passenger", Reference: "PNR-1", Title: "Connection",
	})
	if err != nil {
		t.Fatalf("create case: %v", err)
	}
	if _, err := store.GetCase(context.Background(), "account-2", item.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-account get error = %v", err)
	}
	items, err := store.ListCases(context.Background(), "account-2", "")
	if err != nil {
		t.Fatalf("list cases: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("cross-account list returned %d cases", len(items))
	}
}

func TestCalculateTrustSingleCurrency(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	items := []domain.DecisionRecord{
		{
			ID: "d1", CaseID: "c1", SignalObservedAt: now.Add(-30 * time.Minute),
			Action:  &domain.DecisionAction{Decision: "executed"},
			Outcome: &domain.DecisionOutcome{PredictionResult: "occurred", ActionResult: "succeeded", OccurredAt: now, AvoidedCostMinor: 5000},
		},
	}
	got := calculateTrust(items, map[string]string{"c1": "GBP"}, now)
	if got.Currency != "GBP" {
		t.Errorf("currency = %q, want GBP", got.Currency)
	}
	if got.AvoidedCostMinor != 5000 {
		t.Errorf("avoided = %d, want 5000", got.AvoidedCostMinor)
	}
}

func TestCalculateTrustMixedCurrencySuppressesMoney(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	items := []domain.DecisionRecord{
		{
			ID: "d1", CaseID: "c1", SignalObservedAt: now.Add(-30 * time.Minute),
			Outcome: &domain.DecisionOutcome{PredictionResult: "occurred", OccurredAt: now, AvoidedCostMinor: 5000},
		},
		{
			ID: "d2", CaseID: "c2", SignalObservedAt: now.Add(-30 * time.Minute),
			Outcome: &domain.DecisionOutcome{PredictionResult: "occurred", OccurredAt: now, AvoidedCostMinor: 7000},
		},
	}
	got := calculateTrust(items, map[string]string{"c1": "GBP", "c2": "EUR"}, now)
	if got.Currency != "" {
		t.Errorf("currency = %q, want empty for mixed currencies", got.Currency)
	}
	if got.AvoidedCostMinor != 0 {
		t.Errorf("avoided = %d, want 0 so no cross-currency sum is published", got.AvoidedCostMinor)
	}
	if got.EvaluatedPredictions != 2 {
		t.Errorf("evaluated = %d, want 2; suppressing money must not suppress ratios", got.EvaluatedPredictions)
	}
}

func TestCalculateTrustNoCurrencyKnown(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	items := []domain.DecisionRecord{{ID: "d1", CaseID: "c1"}}
	got := calculateTrust(items, map[string]string{}, now)
	if got.Currency != "" || got.AvoidedCostMinor != 0 {
		t.Errorf("got currency=%q avoided=%d, want empty and 0", got.Currency, got.AvoidedCostMinor)
	}
}
