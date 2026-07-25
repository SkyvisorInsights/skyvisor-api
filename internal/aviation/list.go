package aviation

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// ListQuery filters live/scheduled flights from the provider.
type ListQuery struct {
	Airline string
	DepIATA string
	ArrIATA string
	Status  string
	Limit   int
}

func (q ListQuery) cacheKey() string {
	return strings.ToUpper(fmt.Sprintf("%s|%s|%s|%s|%d", q.Airline, q.DepIATA, q.ArrIATA, q.Status, q.Limit))
}

// FlightLister is implemented by sources that can return filtered flight sets.
type FlightLister interface {
	ListFlights(context.Context, ListQuery) ([]domain.Flight, error)
}

// ListFlights queries Aviationstack with optional filters. At least one of
// airline, dep_iata, arr_iata, or status should be set to avoid unbounded pulls.
func (c *Client) ListFlights(ctx context.Context, q ListQuery) ([]domain.Flight, error) {
	if c.apiKey == "" {
		return nil, ErrUnavailable
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	params := url.Values{"limit": {strconv.Itoa(limit)}}
	if v := strings.TrimSpace(q.Airline); v != "" {
		params.Set("airline_iata", strings.ToUpper(v))
	}
	if v := strings.TrimSpace(q.DepIATA); v != "" {
		params.Set("dep_iata", strings.ToUpper(v))
	}
	if v := strings.TrimSpace(q.ArrIATA); v != "" {
		params.Set("arr_iata", strings.ToUpper(v))
	}
	if v := strings.TrimSpace(q.Status); v != "" {
		params.Set("flight_status", strings.ToLower(v))
	}
	if params.Get("airline_iata") == "" && params.Get("dep_iata") == "" &&
		params.Get("arr_iata") == "" && params.Get("flight_status") == "" {
		// Default to active airborne traffic to keep responses useful and bounded.
		params.Set("flight_status", "active")
	}

	records, err := c.queryFlights(ctx, params)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := make([]domain.Flight, 0, len(records))
	for _, record := range records {
		flight := mapProviderFlight(record, now)
		if flight.Number == "" {
			continue
		}
		out = append(out, flight)
	}
	return out, nil
}

func normalizeFlightNumber(number string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(number), " ", ""))
}
