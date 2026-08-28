package feeds

import (
	"strings"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

func TestAllRegistersEveryCollectorExactlyOnce(t *testing.T) {
	collectors := All(Options{UserAgent: "skyvisor-test/1.0"})
	if len(collectors) == 0 {
		t.Fatal("All returned no collectors")
	}

	// The registry panics on a duplicate layer ID at boot, so this is the cheap
	// place to catch a copy-paste before it takes the process down.
	seen := make(map[string]struct{}, len(collectors))
	for _, collector := range collectors {
		descriptor := collector.Descriptor()
		if _, clash := seen[descriptor.LayerID]; clash {
			t.Fatalf("duplicate layer ID %q", descriptor.LayerID)
		}
		seen[descriptor.LayerID] = struct{}{}
	}

	for _, want := range []string{
		"sigmet.intl", "quake.usgs.m45", "quake.usgs.m25", "eonet",
		"news.gdelt", "gdacs", "fire.firms",
		"notam.faa", "news.reliefweb",
	} {
		if _, ok := seen[want]; !ok {
			t.Errorf("layer %q is not registered", want)
		}
	}
}

func TestAllDescriptorsCarryTheirTerms(t *testing.T) {
	for _, collector := range All(Options{UserAgent: "skyvisor-test/1.0"}) {
		descriptor := collector.Descriptor()

		// Several upstreams permit reuse only with credit, and two forbid
		// commercial use outright. A feed shipped without its terms is a
		// licence breach discovered in public, so this is checked here as well
		// as at registry construction.
		if descriptor.Attribution == "" {
			t.Errorf("layer %q has no attribution", descriptor.LayerID)
		}
		if descriptor.Licence == "" {
			t.Errorf("layer %q has no licence", descriptor.LayerID)
		}
		if descriptor.Interval <= 0 {
			t.Errorf("layer %q has interval %s", descriptor.LayerID, descriptor.Interval)
		}
		if descriptor.TTL <= 0 {
			// Without a TTL an observation whose feed gives no validity window
			// never expires and the reaper cannot retire it.
			t.Errorf("layer %q has no TTL", descriptor.LayerID)
		}
	}
}

func TestAllShipsSomethingBehindEveryTier(t *testing.T) {
	// A tier nobody can reach is a pricing page that lies. This is the check
	// that the gating machinery is actually exercised by the shipped catalogue
	// rather than only by its tests.
	tiers := map[domain.Plan]int{}
	for _, collector := range All(Options{UserAgent: "skyvisor-test/1.0"}) {
		tiers[collector.Descriptor().MinPlan]++
	}
	if tiers[domain.PlanFree] == 0 {
		t.Error("no layer is available on Free")
	}
	if tiers[domain.PlanPro] == 0 {
		t.Error("no layer requires Pro, so the upgrade offers nothing")
	}
}

func TestAllComesUpUsefulWithNoCredentials(t *testing.T) {
	// An unconfigured checkout must come up with a working catalogue rather
	// than a page of layers that all report themselves unavailable. Some layers
	// legitimately need a key; most must not.
	var available, unavailable int
	for _, collector := range All(Options{UserAgent: "skyvisor-test/1.0"}) {
		if collector.Descriptor().Available {
			available++
		} else {
			unavailable++
		}
	}
	if available < unavailable {
		t.Errorf("%d layers available and %d not: an unconfigured checkout is mostly empty", available, unavailable)
	}
	if available == 0 {
		t.Error("no layer works without credentials")
	}
}

func TestCredentialedLayersReportThemselvesUnconfigured(t *testing.T) {
	// Unconfigured is a distinct state from failing. The scheduler skips these
	// rather than retrying and backing off forever against a key that will
	// never arrive on its own.
	withoutKey := All(Options{UserAgent: "skyvisor-test/1.0"})
	withKey := All(Options{UserAgent: "skyvisor-test/1.0", FIRMSMapKey: "a-map-key"})

	unavailable := func(collectors []situation.Collector) map[string]bool {
		out := map[string]bool{}
		for _, collector := range collectors {
			descriptor := collector.Descriptor()
			if !descriptor.Available {
				out[descriptor.LayerID] = true
			}
		}
		return out
	}

	for _, layer := range []string{"fire.firms", "notam.faa", "news.reliefweb"} {
		if !unavailable(withoutKey)[layer] {
			t.Errorf("%s claims to be available with no credential", layer)
		}
	}
	if unavailable(withKey)["fire.firms"] {
		t.Error("fire.firms is still unavailable with a MAP_KEY configured")
	}
}

func TestAllCollectorsAreRegistrable(t *testing.T) {
	// NewRegistry panics on a malformed descriptor, so constructing one here is
	// the assertion.
	registry := situation.NewRegistry(All(Options{UserAgent: "skyvisor-test/1.0"})...)
	if len(registry.Collectors()) == 0 {
		t.Fatal("registry holds no collectors")
	}
}

func TestNonCommercialLayersAreNeverSold(t *testing.T) {
	// Some upstreams forbid commercial use outright. Putting one behind a paid
	// plan is selling it, which is a licence breach rather than a pricing
	// mistake -- so it is checked against the shipped catalogue, next to the
	// wiring it guards.
	//
	// Matching the licence string loosely is deliberate. An earlier version
	// compared against the exact "CC-BY-NC-SA-4.0" GDELT carries, which meant a
	// feed whose terms said "non-commercial" in any other words was gated at a
	// paid tier for months without failing a test.
	for _, collector := range All(Options{UserAgent: "skyvisor-test/1.0"}) {
		descriptor := collector.Descriptor()
		licence := strings.ToLower(descriptor.Licence)
		nonCommercial := strings.Contains(licence, "non-commercial") ||
			strings.Contains(licence, "noncommercial") ||
			strings.Contains(licence, "-nc-") ||
			strings.HasSuffix(licence, "-nc")
		if !nonCommercial {
			continue
		}
		if descriptor.MinPlan != domain.PlanFree {
			t.Errorf("layer %q is licenced %q, which forbids commercial use, but is gated at %s",
				descriptor.LayerID, descriptor.Licence, descriptor.MinPlan)
		}
	}
}
