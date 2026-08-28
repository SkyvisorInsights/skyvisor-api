package feeds

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

func TestAviationWeatherCollectorDescribesItsLayer(t *testing.T) {
	descriptor := NewAviationWeather("http://example.invalid", "test-agent").Descriptor()

	if descriptor.LayerID != "sigmet.intl" {
		t.Errorf("LayerID = %q", descriptor.LayerID)
	}
	if descriptor.Category != situation.CategoryHazard {
		t.Errorf("Category = %q", descriptor.Category)
	}
	if !descriptor.Available {
		t.Error("Available = false, want true: this feed needs no credential")
	}
	// Attribution and licence are required, not decorative: the client renders
	// them and shipping a feed without them is the licence breach, not a nit.
	if descriptor.Attribution == "" {
		t.Error("Attribution is empty")
	}
	if descriptor.Licence == "" {
		t.Error("Licence is empty")
	}
	if descriptor.Interval <= 0 {
		t.Error("Interval must be positive")
	}
}

func TestAviationWeatherCollectFetchesAndParses(t *testing.T) {
	body := loadFixture(t, "isigmet.json")

	var gotPath, gotQuery, gotAgent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotAgent = r.URL.Path, r.URL.RawQuery, r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	batch, err := NewAviationWeather(server.URL, "skyvisor-test/1.0").Collect(context.Background(), situation.State{})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}

	if gotPath != "/api/data/isigmet" {
		t.Errorf("path = %q", gotPath)
	}
	if !strings.Contains(gotQuery, "format=json") {
		t.Errorf("query = %q, want format=json", gotQuery)
	}
	// USGS, EMSC and GDACS all throttle or block a default Go user agent, so
	// the collectors must always identify themselves.
	if gotAgent != "skyvisor-test/1.0" {
		t.Errorf("User-Agent = %q", gotAgent)
	}
	if batch.LayerID != "sigmet.intl" {
		t.Errorf("LayerID = %q", batch.LayerID)
	}
	if len(batch.Observations) != 141 {
		t.Errorf("got %d observations, want 141", len(batch.Observations))
	}
	if batch.ObservedAt.IsZero() {
		t.Error("ObservedAt is zero")
	}
}

func TestAviationWeatherCollectRejectsUpstreamFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream is down", http.StatusBadGateway)
	}))
	defer server.Close()

	_, err := NewAviationWeather(server.URL, "skyvisor-test/1.0").Collect(context.Background(), situation.State{})
	if err == nil {
		t.Fatal("Collect succeeded on a 502")
	}
	// A failing upstream must not read as an empty world, which would delete
	// every live hazard on the next replace-mode write.
	if errors.Is(err, situation.ErrNotModified) {
		t.Fatal("a 502 was reported as unchanged")
	}
}

func TestAviationWeatherCollectSendsStoredValidators(t *testing.T) {
	body := loadFixture(t, "isigmet.json")

	var gotETag string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotETag = r.Header.Get("If-None-Match")
		w.Header().Set("ETag", `W/"v2"`)
		_, _ = w.Write(body)
	}))
	defer server.Close()

	batch, err := NewAviationWeather(server.URL, "skyvisor-test/1.0").
		Collect(context.Background(), situation.State{ETag: `W/"v1"`})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}

	// aviationweather.gov serves validators, so a quiet five-minute cycle
	// should cost a 304 rather than 107 KB.
	if gotETag != `W/"v1"` {
		t.Errorf("If-None-Match = %q", gotETag)
	}
	// The fresh validator has to come back on the batch, or it is never stored
	// and every poll stays unconditional.
	if batch.State.ETag != `W/"v2"` {
		t.Errorf("batch ETag = %q", batch.State.ETag)
	}
	if batch.State.FetchedAt.IsZero() {
		t.Error("batch State.FetchedAt is zero")
	}
}

func TestAviationWeatherCollectReportsNotModified(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	defer server.Close()

	_, err := NewAviationWeather(server.URL, "skyvisor-test/1.0").
		Collect(context.Background(), situation.State{ETag: `W/"v1"`})

	// Not an error: the scheduler treats this as a healthy poll that wrote
	// nothing, which is different from a failure and must not trigger backoff.
	if !errors.Is(err, situation.ErrNotModified) {
		t.Fatalf("err = %v, want ErrNotModified", err)
	}
}

func TestAviationWeatherCollectSkipsReparsingAnIdenticalBody(t *testing.T) {
	body := loadFixture(t, "isigmet.json")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// No validators at all, the awkward case several feeds present.
		_, _ = w.Write(body)
	}))
	defer server.Close()

	collector := NewAviationWeather(server.URL, "skyvisor-test/1.0")
	first, err := collector.Collect(context.Background(), situation.State{})
	if err != nil {
		t.Fatalf("first Collect: %v", err)
	}
	if len(first.Observations) != 141 {
		t.Fatalf("first collect got %d observations, want 141", len(first.Observations))
	}

	_, err = collector.Collect(context.Background(), first.State)
	if !errors.Is(err, situation.ErrNotModified) {
		t.Fatalf("err = %v, want ErrNotModified for a byte-identical body", err)
	}
}
