package feeds

import (
	"strings"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
)

func TestParseGDELTMapsArticlesToNewsObservations(t *testing.T) {
	observations, err := parseGDELT(loadFixture(t, "gdelt.json"), "aviation")
	if err != nil {
		t.Fatalf("parseGDELT: %v", err)
	}
	if len(observations) == 0 {
		t.Fatal("no observations")
	}

	for index, observation := range observations {
		if observation.Category != situation.CategoryNews {
			t.Fatalf("observation %d category = %q", index, observation.Category)
		}
		// News belongs in the rail, not on the globe. A geometry here would put
		// a marker at the origin for every article.
		if len(observation.Geometry) != 0 {
			t.Fatalf("observation %d carries geometry", index)
		}
		if observation.Link == "" {
			t.Fatalf("observation %d has no link", index)
		}
		if observation.Headline == "" {
			t.Fatalf("observation %d has no headline", index)
		}
	}
}

func TestParseGDELTReadsTheCompactSeenDate(t *testing.T) {
	observations, err := parseGDELT(loadFixture(t, "gdelt.json"), "aviation")
	if err != nil {
		t.Fatalf("parseGDELT: %v", err)
	}

	// GDELT stamps 20260828T093000Z: no separators, unlike the RFC3339 EONET
	// sends or the epochs USGS and NOAA send. A failed parse yields a zero time
	// that sorts to the top of the rail forever.
	for index, observation := range observations {
		if observation.ObservedAt.IsZero() {
			t.Fatalf("observation %d has a zero ObservedAt", index)
		}
		if observation.ObservedAt.Location() != time.UTC {
			t.Fatalf("observation %d is not UTC", index)
		}
		if observation.ObservedAt.Year() < 2020 || observation.ObservedAt.Year() > 2100 {
			t.Fatalf("observation %d ObservedAt = %s", index, observation.ObservedAt)
		}
	}
}

func TestParseGDELTRejectsAPlainTextErrorBody(t *testing.T) {
	// GDELT answers a malformed query with HTTP 200 and a plain sentence, so
	// the transport layer sees success. Without this check the body reaches the
	// JSON decoder and surfaces as a syntax error that says nothing about the
	// real cause, which is a query this code built.
	body := []byte("Queries containing OR'd terms must be surrounded by ().")

	_, err := parseGDELT(body, "bad query")
	if err == nil {
		t.Fatal("a plain-text error body was accepted")
	}
	if !strings.Contains(err.Error(), "OR'd terms") {
		t.Errorf("err = %v, want it to carry the provider's own message", err)
	}
}

func TestParseGDELTRejectsTheRateLimitNotice(t *testing.T) {
	// The rate-limit notice also arrives as prose. Treating it as an empty
	// result would look like the world went quiet.
	body := []byte("Please limit requests to one every 5 seconds or contact someone@example.com for larger queries.")

	_, err := parseGDELT(body, "aviation")
	if err == nil {
		t.Fatal("the rate-limit notice was accepted as a result")
	}
}

func TestParseGDELTAcceptsAnEmptyResultSet(t *testing.T) {
	// A query that genuinely matches nothing returns {}. That is not an error,
	// and treating it as one would back the layer off for a quiet hour.
	observations, err := parseGDELT([]byte(`{}`), "aviation")
	if err != nil {
		t.Fatalf("parseGDELT: %v", err)
	}
	if len(observations) != 0 {
		t.Errorf("got %d observations, want 0", len(observations))
	}
}

func TestParseGDELTCollapsesSyndicatedCopies(t *testing.T) {
	// One wire story runs on dozens of sites under the same headline. Left
	// alone it fills the rail with a single event repeated.
	body := []byte(`{"articles":[
        {"url":"https://a.test/1","title":"Airport closed after storm","seendate":"20260828T093000Z","domain":"a.test","language":"English","sourcecountry":"United States"},
        {"url":"https://b.test/2","title":"Airport Closed After Storm","seendate":"20260828T094000Z","domain":"b.test","language":"English","sourcecountry":"United States"},
        {"url":"https://c.test/3","title":"  airport closed after storm  ","seendate":"20260828T095000Z","domain":"c.test","language":"English","sourcecountry":"United States"},
        {"url":"https://d.test/4","title":"Runway reopens","seendate":"20260828T100000Z","domain":"d.test","language":"English","sourcecountry":"United States"}
    ]}`)

	observations, err := parseGDELT(body, "aviation")
	if err != nil {
		t.Fatalf("parseGDELT: %v", err)
	}
	if len(observations) != 2 {
		t.Fatalf("got %d observations, want 2 after dedupe", len(observations))
	}
	// The earliest sighting of a story is the one worth keeping: it is when the
	// event actually surfaced.
	if observations[0].Headline != "Airport closed after storm" {
		t.Errorf("kept %q, want the first sighting", observations[0].Headline)
	}
}

func TestParseGDELTTranslatesLanguageAndCountryNames(t *testing.T) {
	// GDELT sends display names, not codes. Storing "French" in a field
	// documented as BCP-47 would be a quiet lie to every consumer, so known
	// names are translated and the original is always kept alongside.
	body := []byte(`{"articles":[
        {"url":"https://a.test/1","title":"Un aeroport ferme","seendate":"20260828T093000Z","domain":"a.test","language":"French","sourcecountry":"France"},
        {"url":"https://b.test/2","title":"Something in Klingon","seendate":"20260828T093000Z","domain":"b.test","language":"Klingon","sourcecountry":"Qonos"}
    ]}`)

	observations, err := parseGDELT(body, "aviation")
	if err != nil {
		t.Fatalf("parseGDELT: %v", err)
	}
	if len(observations) != 2 {
		t.Fatalf("got %d observations, want 2", len(observations))
	}

	if observations[0].Language != "fr" {
		t.Errorf("Language = %q, want fr", observations[0].Language)
	}
	if observations[0].CountryISO2 != "FR" {
		t.Errorf("CountryISO2 = %q, want FR", observations[0].CountryISO2)
	}
	if observations[0].Attributes["language_name"] != "French" {
		t.Errorf("language_name = %q", observations[0].Attributes["language_name"])
	}

	// An unknown name leaves the typed field empty rather than guessing.
	if observations[1].Language != "" {
		t.Errorf("unknown language mapped to %q, want empty", observations[1].Language)
	}
	if observations[1].CountryISO2 != "" {
		t.Errorf("unknown country mapped to %q, want empty", observations[1].CountryISO2)
	}
	if observations[1].Attributes["language_name"] != "Klingon" {
		t.Errorf("the original name was not kept: %q", observations[1].Attributes["language_name"])
	}
}

func TestParseGDELTIdentitiesAreStableAndUnique(t *testing.T) {
	body := loadFixture(t, "gdelt.json")
	first, err := parseGDELT(body, "aviation")
	if err != nil {
		t.Fatalf("parseGDELT: %v", err)
	}
	second, err := parseGDELT(body, "aviation")
	if err != nil {
		t.Fatalf("parseGDELT: %v", err)
	}

	seen := make(map[string]struct{}, len(first))
	for index, observation := range first {
		if observation.SourceID == "" {
			t.Fatalf("observation %d has an empty SourceID", index)
		}
		if _, clash := seen[observation.SourceID]; clash {
			t.Fatalf("duplicate SourceID %q", observation.SourceID)
		}
		seen[observation.SourceID] = struct{}{}

		if observation.Fingerprint != second[index].Fingerprint {
			t.Fatalf("observation %d fingerprint changed between identical parses", index)
		}
	}
}

func TestParseGDELTSkipsArticlesMissingTheEssentials(t *testing.T) {
	// An article with no URL cannot be opened and one with no title cannot be
	// read. Either way there is nothing to put in the rail.
	body := []byte(`{"articles":[
        {"url":"","title":"No link","seendate":"20260828T093000Z","domain":"a.test"},
        {"url":"https://b.test/2","title":"   ","seendate":"20260828T093000Z","domain":"b.test"},
        {"url":"https://c.test/3","title":"Fine","seendate":"not-a-date","domain":"c.test"},
        {"url":"https://d.test/4","title":"Good one","seendate":"20260828T093000Z","domain":"d.test"}
    ]}`)

	observations, err := parseGDELT(body, "aviation")
	if err != nil {
		t.Fatalf("parseGDELT: %v", err)
	}
	if len(observations) != 1 {
		t.Fatalf("got %d observations, want 1", len(observations))
	}
	if observations[0].Headline != "Good one" {
		t.Errorf("kept %q", observations[0].Headline)
	}
}

func TestParseGDELTRecordsTheQueryThatFoundIt(t *testing.T) {
	observations, err := parseGDELT(loadFixture(t, "gdelt.json"), "(aviation OR airspace)")
	if err != nil {
		t.Fatalf("parseGDELT: %v", err)
	}
	// Several queries feed one layer, so a reader needs to know which topic
	// surfaced a story to make sense of why it is there.
	if got := observations[0].Attributes["query"]; got != "(aviation OR airspace)" {
		t.Errorf("query attribute = %q", got)
	}
}
