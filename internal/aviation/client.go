package aviation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

var (
	ErrUnavailable = errors.New("aviation provider is not configured")
	ErrNotFound    = errors.New("flight not found")
)

type Source interface {
	Flight(context.Context, string) (domain.Flight, error)
}

type Client struct {
	apiKey string
	http   *http.Client
}

func New(apiKey string) *Client {
	return &Client{apiKey: apiKey, http: &http.Client{Timeout: 12 * time.Second}}
}

func (c *Client) Flight(ctx context.Context, number string) (domain.Flight, error) {
	if c.apiKey == "" {
		return domain.Flight{}, ErrUnavailable
	}
	records, err := c.queryFlights(ctx, url.Values{
		"flight_iata": {strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(number), " ", ""))},
		"limit":       {"1"},
	})
	if err != nil {
		return domain.Flight{}, err
	}
	if len(records) == 0 {
		return domain.Flight{}, ErrNotFound
	}
	flight := mapProviderFlight(records[0], time.Now().UTC())
	c.attachInbound(ctx, &flight)
	return flight, nil
}

func (c *Client) queryFlights(ctx context.Context, params url.Values) ([]providerFlight, error) {
	endpoint, _ := url.Parse("https://api.aviationstack.com/v1/flights")
	query := endpoint.Query()
	query.Set("access_key", c.apiKey)
	for key, values := range params {
		for _, value := range values {
			query.Set(key, value)
		}
	}
	endpoint.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("aviation provider status %d", resp.StatusCode)
	}
	var payload struct {
		Data []providerFlight `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Data, nil
}

// attachInbound looks up the aircraft's previous/current inbound leg into the
// departure airport when registration is known ("where's my plane").
func (c *Client) attachInbound(ctx context.Context, flight *domain.Flight) {
	if flight == nil || flight.AircraftRegistration == "" || flight.DepartureIATA == "" {
		return
	}
	// Prefer registration filter when the provider accepts it; fall back to
	// arrivals at the origin airport and match registration client-side.
	params := url.Values{
		"arr_iata": {flight.DepartureIATA},
		"limit":    {"25"},
	}
	// Some Aviationstack plans expose reg_number; harmless if ignored.
	params.Set("reg_number", flight.AircraftRegistration)

	lookupCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	records, err := c.queryFlights(lookupCtx, params)
	if err != nil || len(records) == 0 {
		return
	}
	reg := strings.EqualFold
	target := strings.ToUpper(flight.AircraftRegistration)
	var best *providerFlight
	for i := range records {
		record := &records[i]
		candidate := strings.ToUpper(strings.TrimSpace(record.Aircraft.Registration))
		if candidate == "" || !reg(candidate, target) {
			continue
		}
		// Skip the same scheduled flight number when it is already at origin.
		if strings.EqualFold(record.Flight.IATA, flight.Number) &&
			strings.EqualFold(record.Departure.IATA, flight.DepartureIATA) {
			continue
		}
		best = record
		// Prefer active / airborne legs.
		if strings.EqualFold(record.Status, "active") {
			break
		}
	}
	if best == nil {
		return
	}
	inbound := domain.InboundAircraft{
		Registration:        flight.AircraftRegistration,
		FlightNumber:        best.Flight.IATA,
		Status:              best.Status,
		OriginIATA:          strings.ToUpper(best.Departure.IATA),
		DestinationIATA:     strings.ToUpper(best.Arrival.IATA),
		EstimatedArrival:    best.Arrival.Estimated.Time,
		ArrivalDelayMinutes: best.Arrival.Delay,
	}
	if inbound.EstimatedArrival.IsZero() {
		inbound.EstimatedArrival = best.Arrival.Scheduled.Time
	}
	if !inbound.EstimatedArrival.IsZero() {
		mins := int(time.Until(inbound.EstimatedArrival).Minutes())
		inbound.MinutesUntilArrival = &mins
	}
	// Late risk: inbound arrives after our scheduled departure, or heavy delay.
	dep := flight.EstimatedDeparture
	if dep.IsZero() {
		dep = flight.ScheduledAt
	}
	if !dep.IsZero() && !inbound.EstimatedArrival.IsZero() && inbound.EstimatedArrival.After(dep) {
		inbound.LateRisk = true
		inbound.Message = "Inbound aircraft arrives after your scheduled departure"
	} else if inbound.ArrivalDelayMinutes != nil && *inbound.ArrivalDelayMinutes >= 30 {
		inbound.LateRisk = true
		inbound.Message = "Inbound aircraft is delayed 30+ minutes"
	} else {
		inbound.Message = "Tracking the aircraft assigned to this flight"
	}
	flight.Inbound = &inbound
}

type providerFlight struct {
	Status  string `json:"flight_status"`
	Airline struct {
		Name string `json:"name"`
	} `json:"airline"`
	Flight struct {
		IATA string `json:"iata"`
	} `json:"flight"`
	Departure struct {
		IATA      string         `json:"iata"`
		Terminal  string         `json:"terminal"`
		Gate      flexibleString `json:"gate"`
		Delay     *int           `json:"delay"`
		Scheduled flexibleTime   `json:"scheduled"`
		Estimated flexibleTime   `json:"estimated"`
		Actual    flexibleTime   `json:"actual"`
	} `json:"departure"`
	Arrival struct {
		IATA      string         `json:"iata"`
		Terminal  flexibleString `json:"terminal"`
		Gate      flexibleString `json:"gate"`
		Baggage   flexibleString `json:"baggage"`
		Delay     *int           `json:"delay"`
		Scheduled flexibleTime   `json:"scheduled"`
		Estimated flexibleTime   `json:"estimated"`
		Actual    flexibleTime   `json:"actual"`
	} `json:"arrival"`
	Aircraft struct {
		Registration string `json:"registration"`
		IATA         string `json:"iata"`
	} `json:"aircraft"`
	Live *struct {
		Latitude  float64      `json:"latitude"`
		Longitude float64      `json:"longitude"`
		Altitude  float64      `json:"altitude"`
		Speed     float64      `json:"speed_horizontal"`
		IsGround  bool         `json:"is_ground"`
		Updated   flexibleTime `json:"updated"`
	} `json:"live"`
}

func mapProviderFlight(record providerFlight, now time.Time) domain.Flight {
	observedAt := now.UTC()
	if record.Live != nil && !record.Live.Updated.Time.IsZero() {
		observedAt = record.Live.Updated.Time.UTC()
	}
	flight := domain.Flight{
		Number:                record.Flight.IATA,
		Status:                record.Status,
		Airline:               record.Airline.Name,
		DepartureIATA:         strings.ToUpper(record.Departure.IATA),
		ArrivalIATA:           strings.ToUpper(record.Arrival.IATA),
		DepartureTerminal:     strings.TrimSpace(record.Departure.Terminal),
		DepartureGate:         string(record.Departure.Gate),
		DepartureDelayMinutes: record.Departure.Delay,
		ArrivalTerminal:       string(record.Arrival.Terminal),
		ArrivalGate:           string(record.Arrival.Gate),
		ArrivalBaggage:        string(record.Arrival.Baggage),
		ArrivalDelayMinutes:   record.Arrival.Delay,
		ScheduledAt:           record.Departure.Scheduled.Time,
		EstimatedDeparture:    record.Departure.Estimated.Time,
		EstimatedArrival:      record.Arrival.Estimated.Time,
		ActualDeparture:       record.Departure.Actual.Time,
		ActualArrival:         record.Arrival.Actual.Time,
		AircraftRegistration:  strings.TrimSpace(record.Aircraft.Registration),
		AircraftIATA:          strings.TrimSpace(record.Aircraft.IATA),
		Provenance: &domain.SourceProvenance{
			Provider:   "aviationstack",
			Product:    "flights",
			ObservedAt: observedAt,
			IngestedAt: now.UTC(),
		},
		Freshness: &domain.DataFreshness{
			Status:     "fresh",
			ObservedAt: observedAt,
			StaleAfter: int((2 * time.Minute).Seconds()),
		},
		UpdatedAt: now.UTC(),
	}
	age := now.Sub(observedAt)
	if age < 0 {
		age = 0
	}
	flight.Freshness.AgeSeconds = int(age.Seconds())
	if age > 2*time.Minute {
		flight.Freshness.Status = "stale"
	}
	if record.Live != nil && (record.Live.Latitude != 0 || record.Live.Longitude != 0) {
		flight.Live = &domain.FlightLive{
			Latitude:  record.Live.Latitude,
			Longitude: record.Live.Longitude,
			Altitude:  record.Live.Altitude,
			Speed:     record.Live.Speed,
			IsGround:  record.Live.IsGround,
			UpdatedAt: record.Live.Updated.Time,
		}
	}
	return flight
}

// flexibleString accepts JSON string or number (Aviationstack is inconsistent).
type flexibleString string

func (s *flexibleString) UnmarshalJSON(data []byte) error {
	data = bytesTrimSpace(data)
	if string(data) == "null" {
		*s = ""
		return nil
	}
	if len(data) > 0 && data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		*s = flexibleString(strings.TrimSpace(value))
		return nil
	}
	var number json.Number
	if err := json.Unmarshal(data, &number); err != nil {
		return err
	}
	*s = flexibleString(number.String())
	return nil
}

type flexibleTime struct {
	Time time.Time
}

func (t *flexibleTime) UnmarshalJSON(data []byte) error {
	data = bytesTrimSpace(data)
	if string(data) == "null" || string(data) == `""` {
		t.Time = time.Time{}
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		t.Time = time.Time{}
		return nil
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05Z07:00",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, raw); err == nil {
			t.Time = parsed.UTC()
			return nil
		}
	}
	if unix, err := strconv.ParseInt(raw, 10, 64); err == nil {
		t.Time = time.Unix(unix, 0).UTC()
		return nil
	}
	return fmt.Errorf("unsupported time value %q", raw)
}

func bytesTrimSpace(data []byte) []byte {
	return []byte(strings.TrimSpace(string(data)))
}

// StaticSource is a test double that returns fixed flights by number.
type StaticSource struct {
	Flights map[string]domain.Flight
}

func (s StaticSource) Flight(_ context.Context, number string) (domain.Flight, error) {
	key := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(number), " ", ""))
	flight, ok := s.Flights[key]
	if !ok {
		return domain.Flight{}, ErrNotFound
	}
	if flight.UpdatedAt.IsZero() {
		flight.UpdatedAt = time.Now().UTC()
	}
	return flight, nil
}

func (s StaticSource) ListFlights(_ context.Context, q ListQuery) ([]domain.Flight, error) {
	out := make([]domain.Flight, 0, len(s.Flights))
	dep := strings.ToUpper(strings.TrimSpace(q.DepIATA))
	arr := strings.ToUpper(strings.TrimSpace(q.ArrIATA))
	airline := strings.ToUpper(strings.TrimSpace(q.Airline))
	status := strings.ToLower(strings.TrimSpace(q.Status))
	for _, flight := range s.Flights {
		if airline != "" && !strings.HasPrefix(strings.ToUpper(flight.Number), airline) {
			continue
		}
		if dep != "" && !strings.EqualFold(flight.DepartureIATA, dep) {
			continue
		}
		if arr != "" && !strings.EqualFold(flight.ArrivalIATA, arr) {
			continue
		}
		if status != "" && !strings.EqualFold(flight.Status, status) {
			continue
		}
		copyFlight := flight
		if copyFlight.UpdatedAt.IsZero() {
			copyFlight.UpdatedAt = time.Now().UTC()
		}
		out = append(out, copyFlight)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
