package situation

import (
	"fmt"
	"sort"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// Layer is a catalog entry: everything true about a layer before it is read.
//
// Entitled and Available are deliberately separate. A layer can be unlocked by
// the caller's plan but have no credential registered, and the client must say
// "not configured" rather than showing an upgrade prompt that would not help.
type Layer struct {
	Descriptor
	Entitled bool
}

// Registry is the set of layers this deployment knows about.
//
// The catalog endpoint is built from it, so the client never hardcodes a layer
// list and a layer added here appears without a client release.
type Registry struct {
	descriptors map[string]Descriptor
	collectors  []Collector
	order       []string
}

// NewRegistry indexes collectors by layer.
//
// It panics on a duplicate layer ID or a missing attribution. Both are wiring
// mistakes that cannot be recovered from at runtime and both fail in ways that
// do not look like wiring mistakes later: duplicate layers overwrite each
// other's rows through the (layer_id, source_id) constraint and read as data
// loss, and a missing attribution is a licence breach discovered in public.
// Construction happens once at boot, so failing loudly here is the cheapest
// place to catch either.
func NewRegistry(collectors ...Collector) *Registry {
	registry := &Registry{
		descriptors: make(map[string]Descriptor, len(collectors)),
		collectors:  make([]Collector, 0, len(collectors)),
		order:       make([]string, 0, len(collectors)),
	}

	for _, collector := range collectors {
		descriptor := collector.Descriptor()

		if descriptor.LayerID == "" {
			panic("situation: collector has an empty layer ID")
		}
		if _, exists := registry.descriptors[descriptor.LayerID]; exists {
			panic(fmt.Sprintf("situation: duplicate layer ID %q", descriptor.LayerID))
		}
		if descriptor.Attribution == "" {
			panic(fmt.Sprintf("situation: layer %q has no attribution", descriptor.LayerID))
		}
		if descriptor.Licence == "" {
			panic(fmt.Sprintf("situation: layer %q has no licence", descriptor.LayerID))
		}

		registry.descriptors[descriptor.LayerID] = descriptor
		registry.collectors = append(registry.collectors, collector)
		registry.order = append(registry.order, descriptor.LayerID)
	}

	sort.Strings(registry.order)
	return registry
}

func (r *Registry) Descriptor(layerID string) (Descriptor, bool) {
	descriptor, ok := r.descriptors[layerID]
	return descriptor, ok
}

// Collectors returns every registered collector, for the scheduler.
func (r *Registry) Collectors() []Collector { return r.collectors }

// Catalog lists every layer, marking which the plan may read.
//
// Gated layers stay in the list so the client can render a locked chip with an
// upgrade path rather than hiding the layer and leaving the user unaware it
// exists.
func (r *Registry) Catalog(plan domain.Plan) []Layer {
	layers := make([]Layer, 0, len(r.order))
	for _, layerID := range r.order {
		descriptor := r.descriptors[layerID]
		layers = append(layers, Layer{
			Descriptor: descriptor,
			Entitled:   planAllows(plan, descriptor.MinPlan),
		})
	}
	return layers
}

// Entitled reports whether a plan may read a layer. An unregistered layer is
// never entitled.
func (r *Registry) Entitled(layerID string, plan domain.Plan) bool {
	descriptor, ok := r.descriptors[layerID]
	if !ok {
		return false
	}
	return planAllows(plan, descriptor.MinPlan)
}

// planRank orders plans by what they unlock. Business is a superset of Pro,
// which is a superset of Free.
func planRank(plan domain.Plan) int {
	switch plan {
	case domain.PlanBusiness:
		return 2
	case domain.PlanPro:
		return 1
	default:
		return 0
	}
}

func planAllows(held, required domain.Plan) bool {
	return planRank(held) >= planRank(required)
}

// HistoryWindow is how far back a plan may read observations.
//
// Free sees the current picture, paid plans see enough history to review a
// disruption after the fact.
//
// Derived from the same constants the client is told about in Entitlements
// rather than restated here: two numbers describing one promise drift, and when
// they do the API quietly returns less than it advertised without failing.
func HistoryWindow(plan domain.Plan) time.Duration {
	switch plan {
	case domain.PlanBusiness:
		return domain.BusinessSituationHistoryHours * time.Hour
	case domain.PlanPro:
		return domain.ProSituationHistoryHours * time.Hour
	default:
		return domain.FreeSituationHistoryHours * time.Hour
	}
}
