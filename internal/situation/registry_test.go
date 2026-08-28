package situation

import (
	"context"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

type fakeCollector struct {
	descriptor Descriptor
}

func (f fakeCollector) Descriptor() Descriptor { return f.descriptor }

func (f fakeCollector) Collect(context.Context, State) (Batch, error) {
	return Batch{LayerID: f.descriptor.LayerID}, nil
}

func collector(layerID string, plan domain.Plan, available bool) fakeCollector {
	return fakeCollector{descriptor: Descriptor{
		LayerID:     layerID,
		Label:       layerID,
		Category:    CategoryHazard,
		Kind:        KindMap,
		Geometry:    GeometryPolygon,
		Provider:    "test",
		Interval:    time.Minute,
		MinPlan:     plan,
		Available:   available,
		Attribution: "Test Provider",
		Licence:     "public-domain",
	}}
}

func TestRegistryLooksUpDescriptorsByLayerID(t *testing.T) {
	registry := NewRegistry(
		collector("sigmet.intl", domain.PlanFree, true),
		collector("notam.faa", domain.PlanBusiness, false),
	)

	descriptor, ok := registry.Descriptor("notam.faa")
	if !ok {
		t.Fatal("notam.faa is not registered")
	}
	if descriptor.MinPlan != domain.PlanBusiness {
		t.Errorf("MinPlan = %q", descriptor.MinPlan)
	}
	if _, ok := registry.Descriptor("does.not.exist"); ok {
		t.Error("an unregistered layer reported as present")
	}
}

func TestRegistryRejectsDuplicateLayerIDs(t *testing.T) {
	// Two collectors claiming one layer would have them overwrite each other's
	// observations through the (layer_id, source_id) unique constraint, which
	// looks like data loss rather than a wiring mistake.
	defer func() {
		if recover() == nil {
			t.Error("registering a duplicate layer ID did not panic")
		}
	}()
	NewRegistry(
		collector("sigmet.intl", domain.PlanFree, true),
		collector("sigmet.intl", domain.PlanPro, true),
	)
}

func TestRegistryRequiresAttributionAndLicence(t *testing.T) {
	// Several sources permit reuse only with credit and two forbid commercial
	// use, so a feed without these is a licence breach waiting to ship. Failing
	// at construction is the only point where it cannot be missed.
	broken := collector("sigmet.intl", domain.PlanFree, true)
	broken.descriptor.Attribution = ""

	defer func() {
		if recover() == nil {
			t.Error("registering a layer with no attribution did not panic")
		}
	}()
	NewRegistry(broken)
}

func TestCatalogMarksEntitlementPerPlan(t *testing.T) {
	registry := NewRegistry(
		collector("sigmet.intl", domain.PlanFree, true),
		collector("fire.firms", domain.PlanPro, true),
		collector("notam.faa", domain.PlanBusiness, true),
	)

	byID := func(layers []Layer) map[string]Layer {
		indexed := make(map[string]Layer, len(layers))
		for _, layer := range layers {
			indexed[layer.LayerID] = layer
		}
		return indexed
	}

	free := byID(registry.Catalog(domain.PlanFree))
	// A gated layer stays listed but unentitled, so the rail can render a
	// locked chip with an upgrade path instead of pretending it does not exist.
	if len(free) != 3 {
		t.Fatalf("free catalog lists %d layers, want 3", len(free))
	}
	if !free["sigmet.intl"].Entitled {
		t.Error("sigmet.intl is not entitled on Free")
	}
	if free["fire.firms"].Entitled {
		t.Error("fire.firms is entitled on Free")
	}

	pro := byID(registry.Catalog(domain.PlanPro))
	if !pro["fire.firms"].Entitled {
		t.Error("fire.firms is not entitled on Pro")
	}
	if pro["notam.faa"].Entitled {
		t.Error("notam.faa is entitled on Pro")
	}

	business := byID(registry.Catalog(domain.PlanBusiness))
	if !business["notam.faa"].Entitled {
		t.Error("notam.faa is not entitled on Business")
	}
}

func TestCatalogReportsUnavailableWhenCredentialIsMissing(t *testing.T) {
	registry := NewRegistry(collector("notam.faa", domain.PlanBusiness, false))

	layers := registry.Catalog(domain.PlanBusiness)
	if len(layers) != 1 {
		t.Fatalf("catalog lists %d layers, want 1", len(layers))
	}
	// Unconfigured is a different state from ungated: a Business account is
	// entitled to a layer nobody has registered a key for, and the client must
	// say so rather than showing an upgrade prompt.
	if layers[0].Available {
		t.Error("Available = true with no credential")
	}
	if !layers[0].Entitled {
		t.Error("Entitled = false on the plan that unlocks it")
	}
}

func TestEntitledReportsWhetherAPlanMayReadALayer(t *testing.T) {
	registry := NewRegistry(collector("fire.firms", domain.PlanPro, true))

	if registry.Entitled("fire.firms", domain.PlanFree) {
		t.Error("Free may read a Pro layer")
	}
	if !registry.Entitled("fire.firms", domain.PlanBusiness) {
		t.Error("Business may not read a Pro layer")
	}
	if registry.Entitled("does.not.exist", domain.PlanBusiness) {
		t.Error("an unregistered layer reported as entitled")
	}
}

func TestHistoryWindowMatchesThePublishedEntitlement(t *testing.T) {
	// The service clamps reads with HistoryWindow while the client is told
	// SituationHistoryHours. Two numbers describing one promise: if they drift,
	// the API quietly returns less than it advertised and nothing fails.
	cases := []struct {
		plan  domain.Plan
		hours int
	}{
		{domain.PlanFree, domain.FreeSituationHistoryHours},
		{domain.PlanPro, domain.ProSituationHistoryHours},
		{domain.PlanBusiness, domain.BusinessSituationHistoryHours},
	}

	for _, want := range cases {
		got := HistoryWindow(want.plan)
		if got != time.Duration(want.hours)*time.Hour {
			t.Errorf("HistoryWindow(%s) = %s, want %dh", want.plan, got, want.hours)
		}
	}
}
