package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/billing"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/services"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

type stubSituationCollector struct{ descriptor situation.Descriptor }

func (s stubSituationCollector) Descriptor() situation.Descriptor { return s.descriptor }

func (s stubSituationCollector) Collect(context.Context, situation.State) (situation.Batch, error) {
	return situation.Batch{LayerID: s.descriptor.LayerID}, nil
}

func situationLayer(layerID string, plan domain.Plan) stubSituationCollector {
	return stubSituationCollector{descriptor: situation.Descriptor{
		LayerID: layerID, Label: layerID,
		Category: situation.CategoryHazard, Kind: situation.KindMap,
		Geometry: situation.GeometryPolygon, Provider: "test",
		Interval: 5 * time.Minute, MinPlan: plan, Available: true,
		Attribution: "Test Provider", Licence: "public-domain",
	}}
}

func newsSituationLayer(layerID string) stubSituationCollector {
	return stubSituationCollector{descriptor: situation.Descriptor{
		LayerID: layerID, Label: layerID,
		Category: situation.CategoryNews, Kind: situation.KindNews,
		Geometry: situation.GeometryNone, Provider: "gdeltproject.org",
		Interval: 10 * time.Minute, MinPlan: domain.PlanFree, Available: true,
		Attribution: "The GDELT Project", Licence: "CC-BY-NC-SA-4.0",
	}}
}

func testRouterWithSituation(t *testing.T) http.Handler {
	t.Helper()

	store := situation.NewMemoryStore()
	now := time.Now().UTC()
	if _, err := store.Apply(context.Background(), situation.Batch{
		LayerID: "sigmet.intl",
		Observations: []situation.Observation{{
			LayerID: "sigmet.intl", SourceID: "a", Fingerprint: "fp-a",
			Category: situation.CategoryHazard, Severity: situation.SeveritySevere,
			SeverityScore: 90, Headline: "AMBAE VA",
			Geometry:   json.RawMessage(`{"type":"Point","coordinates":[178,-17]}`),
			BBox:       situation.BBox{MinLon: 178, MinLat: -17, MaxLon: 178, MaxLat: -17},
			ObservedAt: now, ExpiresAt: now.Add(time.Hour),
		}},
		ObservedAt: now,
	}, false); err != nil {
		t.Fatalf("seed store: %v", err)
	}

	if _, err := store.Apply(context.Background(), situation.Batch{
		LayerID: "news.gdelt",
		Observations: []situation.Observation{{
			LayerID: "news.gdelt", SourceID: "n1", Fingerprint: "fp-n1",
			Category: situation.CategoryNews, Severity: situation.SeverityInfo, SeverityScore: 10,
			Headline: "Wire story", Link: "https://example.test/n1",
			Language: "en", CountryISO2: "US",
			ObservedAt: now, ExpiresAt: now.Add(48 * time.Hour),
		}},
		ObservedAt: now,
	}, false); err != nil {
		t.Fatalf("seed news: %v", err)
	}

	registry := situation.NewRegistry(
		situationLayer("sigmet.intl", domain.PlanFree),
		situationLayer("fire.firms", domain.PlanPro),
		newsSituationLayer("news.gdelt"),
	)

	return New(Dependencies{
		Auth:      fakeVerifier{},
		Accounts:  accounts.NewMemoryStore(),
		Billing:   billing.New(billing.Config{DevMode: true}),
		Situation: services.NewSituation(registry, store),
		Ready:     func(context.Context) error { return nil },
	})
}

func TestSituationLayersCatalogIsListed(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/layers", "", "alice-token"))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}

	var payload struct {
		Data []domain.SituationLayer `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	indexed := make(map[string]domain.SituationLayer, len(payload.Data))
	for _, layer := range payload.Data {
		indexed[layer.ID] = layer
	}
	for _, want := range []string{"sigmet.intl", "fire.firms", "news.gdelt"} {
		if _, ok := indexed[want]; !ok {
			t.Fatalf("layer %q is missing from the catalogue", want)
		}
	}
	if !indexed["sigmet.intl"].Entitled {
		t.Error("sigmet.intl is not entitled on Free")
	}
	// The gated layer is listed but locked, so the rail can offer an upgrade
	// rather than hiding a capability the account could buy.
	if indexed["fire.firms"].Entitled {
		t.Error("fire.firms is entitled on Free")
	}
	// News is entitled on every plan: GDELT is CC-BY-NC-SA and cannot be sold.
	if !indexed["news.gdelt"].Entitled {
		t.Error("news.gdelt is not entitled on Free")
	}
	for _, layer := range payload.Data {
		if layer.Attribution == "" || layer.Licence == "" {
			t.Errorf("layer %s is missing attribution or licence", layer.ID)
		}
	}
}

func TestSituationLayerGeoJSONIsServedAsGeoJSON(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/layers/sigmet.intl.geojson", "", "alice-token"))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}

	// MapLibre consumes this URL directly, so the media type and the validator
	// are part of the contract rather than decoration.
	if got := response.Header().Get("Content-Type"); got != "application/geo+json" {
		t.Errorf("Content-Type = %q", got)
	}
	if response.Header().Get("ETag") == "" {
		t.Error("ETag is empty")
	}

	var collection struct {
		Type     string `json:"type"`
		Features []struct {
			Properties map[string]any `json:"properties"`
		} `json:"features"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &collection); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if collection.Type != "FeatureCollection" {
		t.Errorf("type = %q", collection.Type)
	}
	if len(collection.Features) != 1 {
		t.Fatalf("got %d features, want 1", len(collection.Features))
	}
	if collection.Features[0].Properties["layer"] != "sigmet.intl" {
		t.Errorf("properties.layer = %v", collection.Features[0].Properties["layer"])
	}
}

func TestSituationLayerGeoJSONRejectsUnknownLayer(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/layers/nope.geojson", "", "alice-token"))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
}

func TestSituationGatedLayerAnswersPaymentRequired(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/layers/fire.firms.geojson", "", "alice-token"))
	if response.Code != http.StatusPaymentRequired {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}

	// The client renders an upgrade prompt from this, so the body must name the
	// reason and carry the current entitlements alongside it.
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
		Entitlements domain.Entitlements `json:"entitlements"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.Error.Code != "situation_layer_requires_upgrade" {
		t.Errorf("error code = %q", payload.Error.Code)
	}
	if payload.Entitlements.Plan != domain.PlanFree {
		t.Errorf("entitlements plan = %q", payload.Entitlements.Plan)
	}
}

func TestSituationRoutesReportUnavailableWhenNotConfigured(t *testing.T) {
	t.Parallel()
	// SITUATION_ENABLED is off by default, and an unconfigured deployment must
	// answer honestly rather than 404, which would read as a client bug.
	router := testRouter()

	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/layers", "", "alice-token"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
}

func TestSituationNewsIsServed(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/news?limit=10", "", "alice-token"))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}

	var page domain.SituationNewsPage
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(page.Data) != 1 {
		t.Fatalf("got %d items, want 1", len(page.Data))
	}
	if page.Data[0].Headline != "Wire story" {
		t.Errorf("headline = %q", page.Data[0].Headline)
	}
	// GDELT's licence requires credit wherever the content appears.
	if page.Data[0].Attribution == "" {
		t.Error("Attribution is empty")
	}
}

func TestSituationNewsRejectsAMalformedCursor(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	// Cursors travel in URLs and get truncated and retyped. Restarting silently
	// from the top would look like the feed had reset.
	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/news?cursor=nonsense", "", "alice-token"))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
}

func TestSituationNewsRejectsAnOversizedLimit(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/news?limit=0", "", "alice-token"))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
}

func TestSituationEntitlementsWidenOnUpgrade(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	// Resolve the account first so the middleware creates it.
	me := httptest.NewRecorder()
	router.ServeHTTP(me, authenticatedRequest(http.MethodGet, "/v1/me", "", "alice-token"))
	if me.Code != http.StatusOK {
		t.Fatalf("me = %d %s", me.Code, me.Body.String())
	}

	entitled := func() int {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/layers", "", "alice-token"))
		if response.Code != http.StatusOK {
			t.Fatalf("layers = %d %s", response.Code, response.Body.String())
		}
		var payload struct {
			Data []domain.SituationLayer `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		count := 0
		for _, layer := range payload.Data {
			if layer.Entitled {
				count++
			}
		}
		return count
	}

	// The gated layer answers 402 on Free.
	denied := httptest.NewRecorder()
	router.ServeHTTP(denied, authenticatedRequest(http.MethodGet, "/v1/situation/layers/fire.firms.geojson", "", "alice-token"))
	if denied.Code != http.StatusPaymentRequired {
		t.Fatalf("free access = %d, want 402", denied.Code)
	}
	before := entitled()

	upgrade := httptest.NewRecorder()
	router.ServeHTTP(upgrade, authenticatedRequest(http.MethodPost, "/v1/billing/dev-activate-pro", "", "alice-token"))
	if upgrade.Code != http.StatusOK {
		t.Fatalf("activate pro = %d %s", upgrade.Code, upgrade.Body.String())
	}

	// The same request succeeds afterwards. This is the whole product promise
	// of the tier, exercised through the real gate rather than the service API.
	allowed := httptest.NewRecorder()
	router.ServeHTTP(allowed, authenticatedRequest(http.MethodGet, "/v1/situation/layers/fire.firms.geojson", "", "alice-token"))
	if allowed.Code != http.StatusOK {
		t.Fatalf("pro access = %d %s", allowed.Code, allowed.Body.String())
	}
	if after := entitled(); after <= before {
		t.Errorf("entitled layers went from %d to %d on upgrade", before, after)
	}
}

func TestSituationEntitlementsAreReportedOnMe(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/me", "", "bob-token"))
	if response.Code != http.StatusOK {
		t.Fatalf("me = %d %s", response.Code, response.Body.String())
	}

	var account struct {
		Entitlements domain.Entitlements `json:"entitlements"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &account); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// The client builds its rail from these rather than inferring a tier from
	// the plan name, so they have to actually reach it.
	if account.Entitlements.SituationLayerTier != domain.SituationTierCore {
		t.Errorf("SituationLayerTier = %q", account.Entitlements.SituationLayerTier)
	}
	if account.Entitlements.SituationHistoryHours != domain.FreeSituationHistoryHours {
		t.Errorf("SituationHistoryHours = %d", account.Entitlements.SituationHistoryHours)
	}
	if account.Entitlements.CanExportSituation {
		t.Error("CanExportSituation is true on Free")
	}
}

func TestSituationPointRejectsAHalfGivenPosition(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	// Silently ignoring a lone lat would answer confidently about the wrong
	// place, which is worse than refusing.
	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/point?lat=38.7", "", "alice-token"))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
}

func TestSituationPointRejectsAnEmptyQuery(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/point", "", "alice-token"))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
}

func TestSituationPointIsUnavailableWhenNotConfigured(t *testing.T) {
	t.Parallel()
	// The fixture wires no sampler, which is a supported configuration.
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/point?lat=38.7&lon=-9.1", "", "alice-token"))
	// Unavailable, not a bad gateway: nothing upstream was even attempted.
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d body=%s", response.Code, response.Body.String())
	}
}
