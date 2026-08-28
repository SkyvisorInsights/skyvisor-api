package accounts

import (
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestSituationEntitlementsByPlan(t *testing.T) {
	cases := []struct {
		plan         domain.Plan
		tier         string
		historyHours int
		canExport    bool
	}{
		{domain.PlanFree, "core", domain.FreeSituationHistoryHours, false},
		{domain.PlanPro, "pro", domain.ProSituationHistoryHours, false},
		{domain.PlanBusiness, "business", domain.BusinessSituationHistoryHours, true},
	}

	for _, want := range cases {
		t.Run(string(want.plan), func(t *testing.T) {
			got := Account{Plan: want.plan}.Entitlements(0)

			// The client renders its layer rail from this rather than inferring
			// a tier from the plan name, so the two must not be able to drift.
			if got.SituationLayerTier != want.tier {
				t.Errorf("SituationLayerTier = %q, want %q", got.SituationLayerTier, want.tier)
			}
			if got.SituationHistoryHours != want.historyHours {
				t.Errorf("SituationHistoryHours = %d, want %d", got.SituationHistoryHours, want.historyHours)
			}
			// Export puts a public file of somebody else's licensed data on
			// disk, so it is the narrowest gate of the three.
			if got.CanExportSituation != want.canExport {
				t.Errorf("CanExportSituation = %v, want %v", got.CanExportSituation, want.canExport)
			}
		})
	}
}

func TestSituationHistoryGrowsWithThePlan(t *testing.T) {
	free := Account{Plan: domain.PlanFree}.Entitlements(0).SituationHistoryHours
	pro := Account{Plan: domain.PlanPro}.Entitlements(0).SituationHistoryHours
	business := Account{Plan: domain.PlanBusiness}.Entitlements(0).SituationHistoryHours

	// Ordering is the product promise. A future edit that made Pro narrower
	// than Free would be caught here rather than by a confused customer.
	if !(free < pro && pro < business) {
		t.Errorf("history windows are not increasing: free=%d pro=%d business=%d", free, pro, business)
	}
}
