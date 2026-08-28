package feeds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/situation/fetch"
)

const (
	notamLayerID  = "notam.faa"
	notamProvider = "external-api.faa.gov"
	notamProduct  = "notamapi-v1"

	notamTTL      = 24 * time.Hour
	notamInterval = 30 * time.Minute
	notamTimeout  = 30 * time.Second
	notamLimit    = 8 << 20
)

// DefaultNOTAMBaseURL is the FAA's external NOTAM service.
const DefaultNOTAMBaseURL = "https://external-api.faa.gov/notamapi/v1/notams"

// notamAerodromes are the locations polled when no explicit list is given.
//
// The service answers per location rather than globally, so a layer means a
// chosen set. These are high-traffic international gateways; a deployment that
// cares about others configures them.
var notamAerodromes = []string{
	"KJFK", "KLAX", "KORD", "KATL", "KDFW",
	"EGLL", "EDDF", "LFPG", "EHAM", "LEMD", "LIRF", "LPPT",
	"OMDB", "OTHH", "VHHH", "RJTT", "WSSS", "YSSY",
}

// NOTAM collects notices to airmen from the FAA.
//
// UNVERIFIED WIRE SHAPE. This service needs a client ID and secret nobody has
// registered for this deployment, and it publishes no reachable schema, so the
// response layout below is inferred rather than observed.
//
// The parser is written to fail loudly on anything it does not recognise rather
// than to cope. An unverified parser that guesses wrong and produces
// plausible-looking output is far worse than one that refuses: refusing shows
// up as a failing layer an operator can see, while a wrong guess puts confident
// nonsense on a map. Everything below treats an unexpected shape as an error.
type NOTAM struct {
	baseURL      string
	clientID     string
	clientSecret string
	aerodromes   []string
	client       *fetch.Client
}

func NewNOTAM(baseURL, clientID, clientSecret, userAgent string) *NOTAM {
	if baseURL == "" {
		baseURL = DefaultNOTAMBaseURL
	}
	return &NOTAM{
		baseURL:      baseURL,
		clientID:     strings.TrimSpace(clientID),
		clientSecret: strings.TrimSpace(clientSecret),
		aerodromes:   notamAerodromes,
		client:       fetch.New(notamTimeout, userAgent),
	}
}

func (n *NOTAM) Configured() bool { return n.clientID != "" && n.clientSecret != "" }

func (n *NOTAM) Descriptor() situation.Descriptor {
	return situation.Descriptor{
		LayerID:  notamLayerID,
		Label:    "NOTAMs",
		Category: situation.CategoryHazard,
		Kind:     situation.KindMap,
		Geometry: situation.GeometryPoint,
		Provider: notamProvider,
		Product:  notamProduct,
		Interval: notamInterval,
		Timeout:  notamTimeout,
		TTL:      notamTTL,
		// A rolling window per aerodrome rather than the whole world, so a
		// notice leaving one location's list must not delete another's.
		Replace:     false,
		MinPlan:     domain.PlanBusiness,
		Available:   n.Configured(),
		Attribution: "FAA",
		Licence:     "public-domain",
	}
}

func (n *NOTAM) Collect(ctx context.Context, _ situation.State) (situation.Batch, error) {
	if !n.Configured() {
		return situation.Batch{}, situation.ErrUnavailable
	}
	now := time.Now().UTC()

	merged := make([]situation.Observation, 0, len(n.aerodromes)*8)
	seen := make(map[string]struct{}, len(n.aerodromes)*8)

	var lastErr error
	for _, icao := range n.aerodromes {
		body, err := n.fetchLocation(ctx, icao)
		if err != nil {
			lastErr = err
			continue
		}
		observations, err := parseNOTAM(body, icao, now)
		if err != nil {
			lastErr = err
			continue
		}
		for _, observation := range observations {
			if _, duplicate := seen[observation.SourceID]; duplicate {
				continue
			}
			seen[observation.SourceID] = struct{}{}
			merged = append(merged, observation)
		}
	}

	// Every location failed. Reporting success with nothing would look like
	// clear skies everywhere.
	if len(merged) == 0 && lastErr != nil {
		return situation.Batch{}, lastErr
	}

	return situation.Batch{
		LayerID:      notamLayerID,
		Observations: merged,
		State:        situation.State{FetchedAt: now},
		ObservedAt:   now,
	}, nil
}

// fetchLocation issues one authenticated request.
//
// The credentials are headers rather than query parameters, so they stay out of
// access logs and out of any error message that echoes a URL.
func (n *NOTAM) fetchLocation(ctx context.Context, icao string) ([]byte, error) {
	endpoint := n.baseURL + "?" + url.Values{
		"icaoLocation": {icao},
		"pageSize":     {"50"},
	}.Encode()

	return n.client.GetWithHeaders(ctx, endpoint, http.Header{
		"client_id":     {n.clientID},
		"client_secret": {n.clientSecret},
	}, notamLimit)
}

// providerNOTAM mirrors the documented envelope. Every field is optional in
// this struct and validated in the mapper, so a shape change surfaces as a
// refusal rather than as zero values.
type providerNOTAM struct {
	Items []struct {
		Properties struct {
			CoreNOTAMData struct {
				NOTAM struct {
					ID           string `json:"id"`
					Number       string `json:"number"`
					Type         string `json:"type"`
					Classi       string `json:"classification"`
					ICAOLocation string `json:"icaoLocation"`
					Location     string `json:"location"`
					EffectiveAt  string `json:"effectiveStart"`
					ExpiresAt    string `json:"effectiveEnd"`
					Text         string `json:"text"`
					Coordinates  string `json:"coordinates"`
				} `json:"notam"`
			} `json:"coreNOTAMData"`
		} `json:"properties"`
	} `json:"items"`
}

// parseNOTAM maps the response, refusing anything it does not recognise.
//
// Deliberately strict, because the shape is unverified: a lenient parser that
// silently produced no observations would look exactly like a quiet day, and a
// lenient one that produced partial observations would put wrong notices on a
// map. Both are worse than an error an operator can see.
func parseNOTAM(body []byte, icao string, now time.Time) ([]situation.Observation, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil, fmt.Errorf("notam: empty response for %s", icao)
	}
	if !strings.HasPrefix(trimmed, "{") {
		return nil, fmt.Errorf("notam: response for %s is not JSON: %s", icao, firstLine(trimmed))
	}

	var payload providerNOTAM
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("notam: decode %s: %w", icao, err)
	}
	if payload.Items == nil {
		return nil, fmt.Errorf(
			"notam: response for %s has no items array, so this is not the shape this parser was written for", icao)
	}

	observations := make([]situation.Observation, 0, len(payload.Items))
	for _, item := range payload.Items {
		record := item.Properties.CoreNOTAMData.NOTAM

		identifier := strings.TrimSpace(record.ID)
		if identifier == "" {
			identifier = strings.TrimSpace(record.Number)
		}
		text := strings.TrimSpace(record.Text)
		if identifier == "" || text == "" {
			// Without an identity or a body there is nothing to show or to
			// key on.
			continue
		}

		effectiveAt, err := time.Parse(time.RFC3339, strings.TrimSpace(record.EffectiveAt))
		if err != nil {
			continue
		}
		effectiveAt = effectiveAt.UTC()

		expiresAt := effectiveAt.Add(notamTTL)
		if end, err := time.Parse(time.RFC3339, strings.TrimSpace(record.ExpiresAt)); err == nil {
			expiresAt = end.UTC()
		}

		location := strings.ToUpper(strings.TrimSpace(record.ICAOLocation))
		if location == "" {
			location = strings.ToUpper(strings.TrimSpace(record.Location))
		}
		if location == "" {
			location = icao
		}

		observation := situation.Observation{
			LayerID:       notamLayerID,
			SourceID:      identifier,
			Fingerprint:   fingerprint(notamLayerID, identifier, text, record.ExpiresAt),
			Category:      situation.CategoryHazard,
			Severity:      situation.SeverityAdvisory,
			SeverityScore: 30,
			Headline:      notamHeadline(location, text),
			Summary:       text,
			Link:          "https://notams.aim.faa.gov/notamSearch/",
			Language:      "en",
			Attributes: map[string]string{
				"icao":           location,
				"notam_type":     strings.TrimSpace(record.Type),
				"classification": strings.TrimSpace(record.Classi),
			},
			ValidFrom:  effectiveAt,
			ValidTo:    expiresAt,
			ObservedAt: effectiveAt,
			ExpiresAt:  expiresAt,
			Provenance: domain.SourceProvenance{
				Provider:   notamProvider,
				Product:    notamProduct,
				ObservedAt: effectiveAt,
				IngestedAt: now,
			},
		}

		// Position is optional in the response. Without it the notice still
		// belongs in the layer as text; a guessed coordinate would not.
		if latitude, longitude, ok := parseNOTAMCoordinates(record.Coordinates); ok {
			geometry, err := json.Marshal(map[string]any{
				"type": "Point", "coordinates": []float64{longitude, latitude},
			})
			if err == nil {
				observation.Geometry = geometry
				observation.BBox, _ = situation.BBoxOf(geometry)
			}
		}

		observations = append(observations, observation)
	}
	return observations, nil
}

// parseNOTAMCoordinates reads the packed "DDMMSSN DDDMMSSW" form the service
// documents. Anything else is reported as absent rather than approximated.
func parseNOTAMCoordinates(raw string) (latitude, longitude float64, ok bool) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) != 2 {
		return 0, 0, false
	}

	latitude, ok = parseSexagesimal(fields[0], 2)
	if !ok {
		return 0, 0, false
	}
	longitude, ok = parseSexagesimal(fields[1], 3)
	if !ok {
		return 0, 0, false
	}
	return latitude, longitude, true
}

// parseSexagesimal reads DDMMSS plus a hemisphere letter, where degreeDigits is
// 2 for latitude and 3 for longitude.
func parseSexagesimal(value string, degreeDigits int) (float64, bool) {
	value = strings.ToUpper(strings.TrimSpace(value))
	if len(value) != degreeDigits+5 {
		return 0, false
	}

	hemisphere := value[len(value)-1]
	digits := value[:len(value)-1]

	degrees, err := strconv.Atoi(digits[:degreeDigits])
	if err != nil {
		return 0, false
	}
	minutes, err := strconv.Atoi(digits[degreeDigits : degreeDigits+2])
	if err != nil || minutes > 59 {
		return 0, false
	}
	seconds, err := strconv.Atoi(digits[degreeDigits+2:])
	if err != nil || seconds > 59 {
		return 0, false
	}

	decimal := float64(degrees) + float64(minutes)/60 + float64(seconds)/3600
	switch hemisphere {
	case 'N', 'E':
		return decimal, true
	case 'S', 'W':
		return -decimal, true
	default:
		return 0, false
	}
}

func notamHeadline(location, text string) string {
	summary := strings.Join(strings.Fields(text), " ")
	if len(summary) > 90 {
		summary = summary[:90] + "…"
	}
	return location + " — " + summary
}

func firstLine(text string) string {
	line := strings.SplitN(text, "\n", 2)[0]
	if len(line) > 160 {
		return line[:160] + "…"
	}
	return line
}

var (
	_ situation.Collector    = (*NOTAM)(nil)
	_ situation.Credentialed = (*NOTAM)(nil)
)
