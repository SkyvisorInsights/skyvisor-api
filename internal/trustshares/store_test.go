package trustshares

import (
	"context"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func sampleMetrics() domain.DecisionTrustMetrics {
	return domain.DecisionTrustMetrics{
		EvaluatedPredictions:  40,
		ExecutedActions:       12,
		Precision:             0.75,
		FalsePositiveRate:     0.25,
		MedianLeadTimeMinutes: 41,
		ActionSuccessRate:     0.9,
		AvoidedCostMinor:      620000,
		Currency:              "GBP",
		Breakdowns:            []domain.TrustBreakdown{{Dimension: "airport", Value: "LHR", Evaluated: 20, Precision: 0.8, FalsePositiveRate: 0.2}},
		GeneratedAt:           time.Unix(1_700_000_000, 0).UTC(),
	}
}

func TestRedactWithholdsMoneyAndBreakdowns(t *testing.T) {
	expires := time.Unix(1_700_100_000, 0).UTC()
	got := Redact(sampleMetrics(), false, expires, "Q3 review")
	if got.AvoidedCostMinor != nil {
		t.Errorf("avoided cost = %v, want nil when financials are withheld", *got.AvoidedCostMinor)
	}
	if got.Currency != "" {
		t.Errorf("currency = %q, want empty when financials are withheld", got.Currency)
	}
	if got.Breakdowns != nil {
		t.Errorf("breakdowns = %v, want nil when financials are withheld", got.Breakdowns)
	}
	if got.Precision != 0.75 || got.EvaluatedPredictions != 40 {
		t.Errorf("ratios must survive redaction, got precision=%v evaluated=%d", got.Precision, got.EvaluatedPredictions)
	}
	if got.Label != "Q3 review" || !got.ExpiresAt.Equal(expires) {
		t.Errorf("label/expiry not carried: %#v", got)
	}
}

func TestRedactIncludesMoneyWhenOptedIn(t *testing.T) {
	got := Redact(sampleMetrics(), true, time.Unix(1_700_100_000, 0).UTC(), "")
	if got.AvoidedCostMinor == nil || *got.AvoidedCostMinor != 620000 {
		t.Fatalf("avoided cost = %v, want 620000", got.AvoidedCostMinor)
	}
	if got.Currency != "GBP" || len(got.Breakdowns) != 1 {
		t.Errorf("currency/breakdowns not carried: %#v", got)
	}
}

func TestRedactWithholdsMoneyWhenCurrencyUnknown(t *testing.T) {
	metrics := sampleMetrics()
	metrics.Currency = ""
	metrics.AvoidedCostMinor = 0
	got := Redact(metrics, true, time.Unix(1_700_100_000, 0).UTC(), "")
	if got.AvoidedCostMinor != nil {
		t.Errorf("avoided cost = %v, want nil when currency is unknown", *got.AvoidedCostMinor)
	}
}

func TestCreatePersistsOnlyRedactedSnapshot(t *testing.T) {
	store := NewMemoryStore()
	link, err := store.Create(context.Background(), "acct-1", sampleMetrics(), "Q3", false, 0)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if link.Token == "" || link.URLPath != "/trust/"+link.Token {
		t.Fatalf("link = %#v", link)
	}
	if link.IncludeFinancials {
		t.Error("link must report financials withheld")
	}
	stored := store.byToken[link.Token]
	if stored.Report.AvoidedCostMinor != nil || stored.Report.Breakdowns != nil {
		t.Error("withheld fields must never reach storage")
	}
}

func TestCreateAppliesDefaultTTL(t *testing.T) {
	store := NewMemoryStore()
	store.now = func() time.Time { return time.Unix(1_700_000_000, 0).UTC() }
	link, err := store.Create(context.Background(), "acct-1", sampleMetrics(), "", true, 0)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	want := time.Unix(1_700_000_000, 0).UTC().Add(domain.TrustShareDefaultTTLHours * time.Hour)
	if !link.ExpiresAt.Equal(want) {
		t.Errorf("expires = %v, want %v", link.ExpiresAt, want)
	}
}

func TestGetByTokenTreatsExpiredAsNotFound(t *testing.T) {
	store := NewMemoryStore()
	current := time.Unix(1_700_000_000, 0).UTC()
	store.now = func() time.Time { return current }
	link, err := store.Create(context.Background(), "acct-1", sampleMetrics(), "", true, time.Hour)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	current = current.Add(2 * time.Hour)
	if _, err := store.GetByToken(context.Background(), link.Token); err != ErrNotFound {
		t.Errorf("expired lookup err = %v, want ErrNotFound so callers cannot tell expiry from absence", err)
	}
}

func TestRevokeIsAccountScoped(t *testing.T) {
	store := NewMemoryStore()
	link, err := store.Create(context.Background(), "acct-1", sampleMetrics(), "", true, 0)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.Revoke(context.Background(), "acct-2", link.Token); err != ErrNotFound {
		t.Fatalf("cross-account revoke err = %v, want ErrNotFound", err)
	}
	if _, err := store.GetByToken(context.Background(), link.Token); err != nil {
		t.Fatal("cross-account revoke must not delete the share")
	}
	if err := store.Revoke(context.Background(), "acct-1", link.Token); err != nil {
		t.Fatalf("owner revoke: %v", err)
	}
	if _, err := store.GetByToken(context.Background(), link.Token); err != ErrNotFound {
		t.Error("revoked share must be gone")
	}
}

func TestListByAccountOnlyReturnsOwnShares(t *testing.T) {
	store := NewMemoryStore()
	if _, err := store.Create(context.Background(), "acct-1", sampleMetrics(), "", true, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := store.Create(context.Background(), "acct-2", sampleMetrics(), "", true, 0); err != nil {
		t.Fatalf("create: %v", err)
	}
	links, err := store.ListByAccount(context.Background(), "acct-1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(links) != 1 {
		t.Errorf("len = %d, want 1", len(links))
	}
}

func TestTokenEntropy(t *testing.T) {
	store := NewMemoryStore()
	seen := make(map[string]struct{})
	for i := 0; i < 200; i++ {
		link, err := store.Create(context.Background(), "acct-1", sampleMetrics(), "", true, 0)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if len(link.Token) < 32 {
			t.Fatalf("token %q shorter than 32 chars", link.Token)
		}
		if _, dup := seen[link.Token]; dup {
			t.Fatalf("duplicate token %q", link.Token)
		}
		seen[link.Token] = struct{}{}
	}
}
