package feeds

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/fetch"
)

const (
	gdeltLayerID  = "news.gdelt"
	gdeltProvider = "gdeltproject.org"
	gdeltProduct  = "doc-2.0"

	// gdeltTTL is how long a story stays in the rail. Long enough to read back
	// over a shift, short enough that yesterday's news does not crowd out
	// today's.
	gdeltTTL = 48 * time.Hour

	gdeltInterval = 10 * time.Minute
	gdeltTimeout  = 45 * time.Second
	gdeltLimit    = 8 << 20

	// gdeltSeenDateLayout is GDELT's compact stamp: no separators, unlike the
	// RFC3339 EONET sends or the epochs USGS and NOAA send.
	gdeltSeenDateLayout = "20060102T150405Z"

	// gdeltMaxRecords caps one query. GDELT allows more, but the rail is read
	// by a human and the rate limit is the real constraint on volume.
	gdeltMaxRecords = 75

	// GDELTLane serialises every GDELT request behind one slot.
	GDELTLane = "gdelt"

	// GDELTMinInterval is the measured floor between requests.
	//
	// The service documents one request every five seconds and still answered
	// 429 at six, so this is set with room to spare.
	//
	// Exceeding it does not degrade gracefully, and the failure is worse than
	// the documentation implies. Observed on 2026-08-28 while developing this
	// collector: after roughly fifteen requests spread over a session, the host
	// stopped answering at the TCP layer entirely — connect failing outright,
	// not a 429 — while every other feed remained reachable from the same
	// machine. Recovery took longer than an hour.
	//
	// Two consequences worth keeping in mind. Ad-hoc probing against the live
	// service during development is what trips this, so use a stub. And the
	// rail must be treated as best-effort in production: Collect returns an
	// error when every query fails, which lets the scheduler back the layer off
	// and leaves the other layers untouched.
	GDELTMinInterval = 10 * time.Second
)

// DefaultGDELTQueries are the topics the rail carries out of the box.
//
// Each is one request, and requests are serialised ten seconds apart, so the
// list length is directly the refresh latency of the rail. Terms are OR'd
// inside parentheses because GDELT rejects unparenthesised OR outright.
var DefaultGDELTQueries = []string{
	"(aviation OR airspace OR airport)",
	"(earthquake OR flood OR wildfire)",
	"(conflict OR airstrike OR ceasefire)",
}

// gdeltLanguages maps GDELT's display names onto BCP-47.
//
// GDELT sends "French", not "fr". Storing the display name in a field
// documented as BCP-47 would be a quiet lie to every consumer, so unknown
// names leave the typed field empty and the original is always kept in
// attributes.
var gdeltLanguages = map[string]string{
	"english": "en", "spanish": "es", "french": "fr", "german": "de",
	"portuguese": "pt", "italian": "it", "dutch": "nl", "russian": "ru",
	"ukrainian": "uk", "polish": "pl", "turkish": "tr", "arabic": "ar",
	"persian": "fa", "hebrew": "he", "hindi": "hi", "bengali": "bn",
	"chinese": "zh", "japanese": "ja", "korean": "ko", "vietnamese": "vi",
	"thai": "th", "indonesian": "id", "malay": "ms", "swedish": "sv",
	"norwegian": "no", "danish": "da", "finnish": "fi", "greek": "el",
	"czech": "cs", "romanian": "ro", "hungarian": "hu", "bulgarian": "bg",
	"serbian": "sr", "croatian": "hr", "slovak": "sk", "catalan": "ca",
}

// gdeltCountries maps GDELT's country names onto ISO 3166-1 alpha-2.
//
// Deliberately partial. It covers what the feed actually produces in volume;
// an unrecognised name leaves the typed field empty rather than being guessed
// at, and the display name survives in attributes either way.
var gdeltCountries = map[string]string{
	"united states": "US", "united kingdom": "GB", "china": "CN", "japan": "JP",
	"germany": "DE", "france": "FR", "spain": "ES", "italy": "IT",
	"portugal": "PT", "netherlands": "NL", "belgium": "BE", "switzerland": "CH",
	"austria": "AT", "sweden": "SE", "norway": "NO", "denmark": "DK",
	"finland": "FI", "poland": "PL", "ukraine": "UA", "russia": "RU",
	"turkey": "TR", "greece": "GR", "israel": "IL", "india": "IN",
	"pakistan": "PK", "bangladesh": "BD", "indonesia": "ID", "malaysia": "MY",
	"singapore": "SG", "thailand": "TH", "vietnam": "VN", "philippines": "PH",
	"australia": "AU", "new zealand": "NZ", "canada": "CA", "mexico": "MX",
	"brazil": "BR", "argentina": "AR", "chile": "CL", "colombia": "CO",
	"south africa": "ZA", "nigeria": "NG", "kenya": "KE", "egypt": "EG",
	"morocco": "MA", "saudi arabia": "SA", "united arab emirates": "AE",
	"qatar": "QA", "south korea": "KR", "ireland": "IE", "romania": "RO",
	"czech republic": "CZ", "hungary": "HU", "bulgaria": "BG", "croatia": "HR",
}

type providerArticle struct {
	URL           string `json:"url"`
	Title         string `json:"title"`
	SeenDate      string `json:"seendate"`
	Domain        string `json:"domain"`
	Language      string `json:"language"`
	SourceCountry string `json:"sourcecountry"`
	SocialImage   string `json:"socialimage"`
}

// gdeltError recognises the plain-text replies GDELT sends with HTTP 200.
//
// A malformed query or a breached rate limit does not produce a 4xx: it
// produces a sentence. The transport layer sees success, so without this the
// body reaches the JSON decoder and surfaces as a syntax error that says
// nothing about the real cause.
func gdeltError(body []byte) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return fmt.Errorf("gdelt returned an empty body")
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return nil
	}

	message := string(trimmed)
	if len(message) > 300 {
		message = message[:300] + "…"
	}
	return fmt.Errorf("gdelt refused the request: %s", message)
}

// newsKey collapses syndicated copies of one story.
//
// A wire report runs on dozens of sites under the same headline; left alone it
// fills the rail with a single event repeated. Keyed on the headline alone
// rather than headline plus domain, because the domain is exactly what differs
// between the copies.
func newsKey(title string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(title))), " ")
}

func parseGDELT(body []byte, query string) ([]situation.Observation, error) {
	return parseGDELTAt(body, query, time.Now().UTC())
}

func parseGDELTAt(body []byte, query string, now time.Time) ([]situation.Observation, error) {
	if err := gdeltError(body); err != nil {
		return nil, err
	}

	var payload struct {
		Articles []providerArticle `json:"articles"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode gdelt: %w", err)
	}

	observations := make([]situation.Observation, 0, len(payload.Articles))
	seen := make(map[string]struct{}, len(payload.Articles))

	for _, article := range payload.Articles {
		link := strings.TrimSpace(article.URL)
		headline := strings.TrimSpace(article.Title)
		if link == "" || headline == "" {
			continue
		}

		observedAt, err := time.Parse(gdeltSeenDateLayout, strings.TrimSpace(article.SeenDate))
		if err != nil {
			continue
		}
		observedAt = observedAt.UTC()

		// First sighting wins: it is when the story actually surfaced.
		key := newsKey(headline)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}

		attributes := map[string]string{"query": query}
		if domain := strings.TrimSpace(article.Domain); domain != "" {
			attributes["domain"] = domain
		}
		if name := strings.TrimSpace(article.Language); name != "" {
			attributes["language_name"] = name
		}
		if name := strings.TrimSpace(article.SourceCountry); name != "" {
			attributes["country_name"] = name
		}

		observation := situation.Observation{
			LayerID:  gdeltLayerID,
			SourceID: gdeltSourceID(link),
			// Keyed on the link and the headline: GDELT re-reports the same
			// article across polls, and a fingerprint including the sighting
			// time would rewrite the whole rail every ten minutes.
			Fingerprint:   fingerprint(gdeltLayerID, link, headline),
			Category:      situation.CategoryNews,
			Severity:      situation.SeverityInfo,
			SeverityScore: 10,
			Headline:      headline,
			Link:          link,
			Language:      gdeltLanguages[strings.ToLower(strings.TrimSpace(article.Language))],
			CountryISO2:   gdeltCountries[strings.ToLower(strings.TrimSpace(article.SourceCountry))],
			Attributes:    attributes,
			ObservedAt:    observedAt,
			ExpiresAt:     observedAt.Add(gdeltTTL),
			Provenance: domain.SourceProvenance{
				Provider:   gdeltProvider,
				Product:    gdeltProduct,
				ObservedAt: observedAt,
				IngestedAt: now,
			},
		}
		observations = append(observations, observation)
	}
	return observations, nil
}

func gdeltSourceID(link string) string {
	return fingerprint(gdeltLayerID, link)[:32]
}

// GDELT collects world news matching a fixed set of queries.
//
// Licensing note: GDELT is CC-BY-NC-SA 4.0, which forbids commercial use. This
// layer is therefore available on every plan and must never sit behind a paid
// tier — see the Descriptor's MinPlan.
type GDELT struct {
	baseURL string
	queries []string
	client  *fetch.Client
}

// DefaultGDELTBaseURL is the public DOC 2.0 endpoint.
const DefaultGDELTBaseURL = "https://api.gdeltproject.org/api/v2/doc/doc"

func NewGDELT(baseURL string, queries []string, userAgent string) *GDELT {
	if baseURL == "" {
		baseURL = DefaultGDELTBaseURL
	}
	if len(queries) == 0 {
		queries = DefaultGDELTQueries
	}
	return &GDELT{
		baseURL: baseURL,
		queries: queries,
		client:  fetch.New(gdeltTimeout, userAgent),
	}
}

func (g *GDELT) Descriptor() situation.Descriptor {
	return situation.Descriptor{
		LayerID:  gdeltLayerID,
		Label:    "World news",
		Category: situation.CategoryNews,
		Kind:     situation.KindNews,
		Geometry: situation.GeometryNone,
		Provider: gdeltProvider,
		Product:  gdeltProduct,
		Interval: gdeltInterval,
		// One request per query, serialised ten seconds apart, plus headroom.
		Timeout: gdeltTimeout * time.Duration(len(g.queries)+1),
		TTL:     gdeltTTL,
		// Each poll is a window over a moving corpus, not the whole of the
		// news. Replacing would delete every story the latest query happened
		// not to return.
		Replace: false,
		// Free on every plan, and not by accident: GDELT is CC-BY-NC-SA 4.0,
		// so putting this behind a paid tier would breach the licence.
		MinPlan:     domain.PlanFree,
		Available:   true,
		Attribution: "The GDELT Project",
		Licence:     "CC-BY-NC-SA-4.0",
	}
}

// Lane pins GDELT to a single-slot queue.
//
// Its rate limit is the tightest of any feed here and it does not fail
// gracefully under pressure, so its requests must never overlap — with each
// other or with a second scheduler cycle.
func (g *GDELT) Lane() string { return GDELTLane }

// MinInterval is the floor between consecutive requests in the lane.
func (g *GDELT) MinInterval() time.Duration { return GDELTMinInterval }

func (g *GDELT) Collect(ctx context.Context, _ situation.State) (situation.Batch, error) {
	now := time.Now().UTC()

	// Deduplicated across queries as well as within them: a story about an
	// airstrike on an airport legitimately matches two of the default topics.
	merged := make([]situation.Observation, 0, len(g.queries)*gdeltMaxRecords)
	seen := make(map[string]struct{}, len(g.queries)*gdeltMaxRecords)

	var lastErr error
	for index, query := range g.queries {
		if index > 0 {
			// Spacing enforced here as well as by the lane: one Collect makes
			// several requests, and the lane only guards the boundary between
			// collectors.
			select {
			case <-ctx.Done():
				return situation.Batch{}, ctx.Err()
			case <-time.After(GDELTMinInterval):
			}
		}

		body, err := g.client.Get(ctx, g.queryURL(query), gdeltLimit)
		if err != nil {
			lastErr = err
			continue
		}

		observations, err := parseGDELTAt(body, query, now)
		if err != nil {
			lastErr = err
			continue
		}

		for _, observation := range observations {
			key := newsKey(observation.Headline)
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, observation)
		}
	}

	// Every query failed. Reporting success with nothing would look like a
	// quiet news day and would clear the rail on the next expiry sweep.
	if len(merged) == 0 && lastErr != nil {
		return situation.Batch{}, lastErr
	}

	return situation.Batch{
		LayerID:      gdeltLayerID,
		Observations: merged,
		State:        situation.State{FetchedAt: now},
		ObservedAt:   now,
	}, nil
}

func (g *GDELT) queryURL(query string) string {
	values := url.Values{}
	values.Set("query", query)
	values.Set("mode", "artlist")
	values.Set("format", "json")
	values.Set("maxrecords", fmt.Sprintf("%d", gdeltMaxRecords))
	values.Set("timespan", "2d")
	values.Set("sort", "datedesc")
	return g.baseURL + "?" + values.Encode()
}

var (
	_ situation.Collector  = (*GDELT)(nil)
	_ situation.Serialized = (*GDELT)(nil)
)
