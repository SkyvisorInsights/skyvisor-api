//go:build live

// Live-credential verification for the feeds whose wire shape could not be
// checked without a key.
//
// These are excluded from the default build on purpose. They talk to third
// parties, so including them would make the suite fail whenever an upstream is
// down, and they need credentials CI does not have.
//
//	go test -tags=live ./internal/situation/feeds -run TestLive
//
// Each test skips when its credential is absent, so running the whole file with
// one key configured verifies that one feed and says nothing about the others.
//
// The assertions are deliberately about shape rather than a 200. Every parser
// here was written against documentation instead of a payload, so the failure
// these guard against is a request that succeeds and yields nothing usable:
// zero observations, or times that silently parsed to the zero value.
package feeds

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

const liveUserAgent = "skyvisor-insight/1.0 (+https://skyvisor.app)"

// credential returns the named environment variables, skipping the test unless
// every one of them is set.
func credential(t *testing.T, names ...string) []string {
	t.Helper()
	values := make([]string, 0, len(names))
	for _, name := range names {
		value := os.Getenv(name)
		if value == "" {
			t.Skipf("%s is not set", name)
		}
		values = append(values, value)
	}
	return values
}

// assertUsableBatch is the shared contract every live feed must meet. A feed
// that returns 200 and nothing usable has not been verified.
func assertUsableBatch(t *testing.T, collector situation.Collector, batch situation.Batch) {
	t.Helper()
	descriptor := collector.Descriptor()

	if len(batch.Observations) == 0 {
		t.Fatal("no observations: the request succeeded but produced nothing usable")
	}
	t.Logf("%s returned %d observations", descriptor.LayerID, len(batch.Observations))

	seen := make(map[string]struct{}, len(batch.Observations))
	for i, observation := range batch.Observations {
		if observation.LayerID != descriptor.LayerID {
			t.Errorf("observation %d has layer %q, want %q", i, observation.LayerID, descriptor.LayerID)
		}
		if observation.SourceID == "" {
			t.Errorf("observation %d has no SourceID, so it cannot be upserted", i)
			continue
		}
		if _, clash := seen[observation.SourceID]; clash {
			// The store's unique key is (layer_id, source_id): duplicates within
			// one batch mean rows silently overwrite each other.
			t.Errorf("duplicate SourceID %q within one batch", observation.SourceID)
		}
		seen[observation.SourceID] = struct{}{}

		// A wrong time layout yields the zero value, which sorts to the top of
		// the news rail forever and reads as a ranking bug rather than a
		// parsing one.
		if observation.ObservedAt.IsZero() {
			t.Errorf("observation %d (%s) has a zero ObservedAt", i, observation.SourceID)
		}
		if loc := observation.ObservedAt.Location(); loc != time.UTC {
			t.Errorf("observation %d ObservedAt is in %v, want UTC", i, loc)
		}
		if observation.ExpiresAt.IsZero() {
			t.Errorf("observation %d has no ExpiresAt, so the reaper can never retire it", i)
		}
		if observation.Fingerprint == "" {
			t.Errorf("observation %d has no fingerprint, so every poll rewrites it", i)
		}

		if descriptor.Geometry != situation.GeometryNone {
			if len(observation.Geometry) == 0 {
				t.Errorf("observation %d (%s) has no geometry on a %s layer",
					i, observation.SourceID, descriptor.Geometry)
				continue
			}
			var probe struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(observation.Geometry, &probe); err != nil {
				t.Errorf("observation %d geometry is not JSON: %v", i, err)
			} else if probe.Type == "" {
				t.Errorf("observation %d geometry has no type member", i)
			}
		}
	}
}

// assertStableFingerprints runs a second collection and checks that unchanged
// records keep their fingerprint. An unstable fingerprint makes every poll look
// like a change, which rewrites the table and fires alerts on nothing.
func assertStableFingerprints(t *testing.T, collector situation.Collector, first situation.Batch) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	second, err := collector.Collect(ctx, situation.State{})
	if err != nil {
		t.Skipf("second collection failed, cannot compare: %v", err)
	}

	previous := make(map[string]string, len(first.Observations))
	for _, observation := range first.Observations {
		previous[observation.SourceID] = observation.Fingerprint
	}
	var compared, differing int
	for _, observation := range second.Observations {
		was, ok := previous[observation.SourceID]
		if !ok {
			continue // genuinely new between the two calls
		}
		compared++
		if was != observation.Fingerprint {
			differing++
		}
	}
	if compared == 0 {
		t.Skip("no overlapping records between the two collections")
	}
	if differing > 0 {
		t.Errorf("%d of %d records changed fingerprint without changing: every poll will rewrite them",
			differing, compared)
	}
}

// collectLive runs one collection under a timeout and fails on error.
func collectLive(t *testing.T, collector situation.Collector) situation.Batch {
	t.Helper()
	if !collector.Descriptor().Available {
		t.Fatal("collector reports itself unavailable despite a configured credential")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	batch, err := collector.Collect(ctx, situation.State{})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return batch
}

func TestLiveFIRMS(t *testing.T) {
	key := credential(t, "NASA_FIRMS_MAP_KEY")[0]
	collector := NewFIRMS("", key, liveUserAgent)

	batch := collectLive(t, collector)
	assertUsableBatch(t, collector, batch)
	assertStableFingerprints(t, collector, batch)
}

func TestLiveNOTAM(t *testing.T) {
	values := credential(t, "FAA_NOTAM_CLIENT_ID", "FAA_NOTAM_CLIENT_SECRET")
	collector := NewNOTAM("", values[0], values[1], liveUserAgent)

	batch := collectLive(t, collector)
	assertUsableBatch(t, collector, batch)
	assertStableFingerprints(t, collector, batch)
}

func TestLiveReliefWeb(t *testing.T) {
	appName := credential(t, "RELIEFWEB_APPNAME")[0]
	collector := NewReliefWeb("", appName, liveUserAgent)

	batch := collectLive(t, collector)
	assertUsableBatch(t, collector, batch)
	assertStableFingerprints(t, collector, batch)
}
