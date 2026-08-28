//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/billing"
	"github.com/SkyvisorInsights/skyvisor-api/internal/services"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/feeds"
	"github.com/SkyvisorInsights/skyvisor-api/internal/testsupport"
)

// TestSituationEndToEndFromCollectorToGeoJSON exercises the whole stack the way
// production runs it: the scheduler polls a collector, the Postgres store
// persists what it produced, and the HTTP layer serves it back as GeoJSON.
//
// Only the upstream is a stand-in, and it replays a captured NOAA response, so
// the parsing under test is the parsing that runs in production.
func TestSituationEndToEndFromCollectorToGeoJSON(t *testing.T) {
	// Its own database: `go test ./...` runs packages in parallel and both this
	// package and internal/situation truncate these tables.
	pool := testsupport.Database(t, "httpapi")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `truncate table situation_observations, situation_sources`); err != nil {
		t.Fatalf("clean: %v", err)
	}

	fixture := freshenSigmetFixture(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture)
	}))
	defer upstream.Close()

	// Only the SIGMET collector: this test drives one stubbed upstream, and
	// including the others would have them reach the real internet.
	registry := situation.NewRegistry(
		feeds.NewAviationWeather(upstream.URL, "skyvisor-test/1.0"),
	)
	store := situation.NewPostgresStore(pool)

	scheduler := situation.NewScheduler(registry, store)
	if err := scheduler.RunOnce(ctx); err != nil {
		t.Fatalf("scheduler: %v", err)
	}

	router := New(Dependencies{
		Auth:      fakeVerifier{},
		Accounts:  accounts.NewMemoryStore(),
		Billing:   billing.New(billing.Config{DevMode: true}),
		Situation: services.NewSituation(registry, store),
		Ready:     func(context.Context) error { return nil },
	})

	// Resolve the account, then put it on Business so the plan's history window
	// does not filter the fixture. The window itself is covered by its own test;
	// confounding it here would make a feature count assert two things at once.
	me := httptest.NewRecorder()
	router.ServeHTTP(me, authenticatedRequest(http.MethodGet, "/v1/me", "", "alice-token"))
	if me.Code != http.StatusOK {
		t.Fatalf("me = %d %s", me.Code, me.Body.String())
	}
	upgrade := httptest.NewRecorder()
	router.ServeHTTP(upgrade, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-business", "", "alice-token"))
	if upgrade.Code != http.StatusOK {
		t.Fatalf("activate business = %d %s", upgrade.Code, upgrade.Body.String())
	}

	catalog := httptest.NewRecorder()
	router.ServeHTTP(catalog, authenticatedRequest(http.MethodGet, "/v1/situation/layers", "", "alice-token"))
	if catalog.Code != http.StatusOK {
		t.Fatalf("catalog = %d %s", catalog.Code, catalog.Body.String())
	}

	var catalogPayload struct {
		Data []struct {
			ID    string `json:"id"`
			Count int    `json:"count"`
		} `json:"data"`
	}
	if err := json.Unmarshal(catalog.Body.Bytes(), &catalogPayload); err != nil {
		t.Fatalf("unmarshal catalog: %v", err)
	}
	if len(catalogPayload.Data) != 1 {
		t.Fatalf("catalog lists %d layers, want 1", len(catalogPayload.Data))
	}
	if catalogPayload.Data[0].ID != "sigmet.intl" {
		t.Fatalf("catalog lists %q, want sigmet.intl", catalogPayload.Data[0].ID)
	}
	if catalogPayload.Data[0].Count != 141 {
		t.Errorf("catalog count = %d, want 141", catalogPayload.Data[0].Count)
	}

	layer := httptest.NewRecorder()
	router.ServeHTTP(layer, authenticatedRequest(http.MethodGet, "/v1/situation/layers/sigmet.intl.geojson", "", "alice-token"))
	if layer.Code != http.StatusOK {
		t.Fatalf("layer = %d %s", layer.Code, layer.Body.String())
	}

	var collection struct {
		Type     string `json:"type"`
		Features []struct {
			Geometry struct {
				Type string `json:"type"`
			} `json:"geometry"`
			Properties map[string]any `json:"properties"`
		} `json:"features"`
	}
	if err := json.Unmarshal(layer.Body.Bytes(), &collection); err != nil {
		t.Fatalf("unmarshal layer: %v", err)
	}
	if collection.Type != "FeatureCollection" {
		t.Errorf("type = %q", collection.Type)
	}
	if len(collection.Features) != 141 {
		t.Fatalf("got %d features, want 141", len(collection.Features))
	}

	// The AREAS record must survive the whole round trip as a MultiPolygon
	// rather than being flattened somewhere between the parser and the wire.
	var multiPolygons int
	for _, feature := range collection.Features {
		if feature.Geometry.Type == "MultiPolygon" {
			multiPolygons++
		}
	}
	if multiPolygons != 1 {
		t.Errorf("got %d MultiPolygon features, want 1", multiPolygons)
	}

	// A second cycle over an unchanged upstream must not duplicate anything.
	scheduler2 := situation.NewScheduler(registry, store)
	if err := scheduler2.RunOnce(ctx); err != nil {
		t.Fatalf("second scheduler cycle: %v", err)
	}

	again := httptest.NewRecorder()
	router.ServeHTTP(again, authenticatedRequest(http.MethodGet, "/v1/situation/layers/sigmet.intl.geojson", "", "alice-token"))
	var recollection struct {
		Features []json.RawMessage `json:"features"`
	}
	if err := json.Unmarshal(again.Body.Bytes(), &recollection); err != nil {
		t.Fatalf("unmarshal second layer: %v", err)
	}
	if len(recollection.Features) != 141 {
		t.Errorf("after a second cycle got %d features, want 141", len(recollection.Features))
	}

	// The ETag must be stable across identical responses, or the browser's
	// conditional GET never saves a byte.
	if layer.Header().Get("ETag") != again.Header().Get("ETag") {
		t.Errorf("ETag changed across identical responses: %q vs %q",
			layer.Header().Get("ETag"), again.Header().Get("ETag"))
	}
}

// freshenSigmetFixture shifts the captured SIGMET timestamps forward so they
// are current.
//
// The fixture is a frozen snapshot: left as recorded, almost every bulletin in
// it has passed its validity window, so the store expires it and the plan's
// history window hides the rest. Both behaviours are correct, and asserting a
// feature count against stale data would test the calendar rather than the
// code. Shifting preserves every relative interval, so parsing, expiry and the
// history window are all still exercised for real.
func freshenSigmetFixture(t *testing.T) []byte {
	t.Helper()

	raw, err := os.ReadFile("testdata/isigmet.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	var records []map[string]any
	if err := json.Unmarshal(raw, &records); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}

	var latest float64
	for _, record := range records {
		if from, ok := record["validTimeFrom"].(float64); ok && from > latest {
			latest = from
		}
	}
	if latest == 0 {
		t.Fatal("fixture has no validTimeFrom values")
	}

	shift := float64(time.Now().UTC().Unix()) - latest
	for _, record := range records {
		for _, field := range []string{"validTimeFrom", "validTimeTo"} {
			if value, ok := record[field].(float64); ok {
				record[field] = value + shift
			}
		}
		if receipt, ok := record["receiptTime"].(string); ok {
			if parsed, err := time.Parse(time.RFC3339, receipt); err == nil {
				record["receiptTime"] = parsed.Add(time.Duration(shift) * time.Second).
					UTC().Format(time.RFC3339Nano)
			}
		}
	}

	freshened, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("encode fixture: %v", err)
	}
	return freshened
}
