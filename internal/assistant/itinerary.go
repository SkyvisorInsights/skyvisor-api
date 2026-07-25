package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

var ErrNoItinerary = errors.New("no itinerary found in the provided text")

// Importer extracts a structured itinerary from unstructured booking text
// (pasted confirmation emails, e-tickets, and similar).
type Importer interface {
	ExtractItinerary(context.Context, string) (Itinerary, error)
}

// Itinerary is the provider-neutral extraction result. Times stay as strings
// exactly as the model produced them; ToCreateTrip parses them tolerantly.
type Itinerary struct {
	Name     string             `json:"name"`
	StartsAt string             `json:"starts_at"`
	Segments []ItinerarySegment `json:"segments"`
}

type ItinerarySegment struct {
	FlightNumber     string `json:"flight_number"`
	DepartureIATA    string `json:"departure_iata"`
	ArrivalIATA      string `json:"arrival_iata"`
	DepartsAt        string `json:"departs_at"`
	ArrivesAt        string `json:"arrives_at"`
	BookingReference string `json:"booking_reference"`
	Notes            string `json:"notes"`
}

const itineraryPrompt = `You extract flight itineraries from booking confirmations, e-tickets, and travel emails.

Return ONLY a JSON object with this exact shape, no prose and no markdown fences:
{
  "name": "short trip name such as \"Lisbon to London\"",
  "starts_at": "first departure as RFC 3339 UTC, or \"\" if unknown",
  "segments": [
    {
      "flight_number": "IATA flight number such as TP1363",
      "departure_iata": "three-letter airport code or \"\"",
      "arrival_iata": "three-letter airport code or \"\"",
      "departs_at": "RFC 3339 with timezone offset, or \"\" if unknown",
      "arrives_at": "RFC 3339 with timezone offset, or \"\" if unknown",
      "booking_reference": "PNR/booking code or \"\"",
      "notes": "seat, class, baggage or other short remarks, or \"\""
    }
  ]
}

Rules:
- Only include flights that are actually in the text. Never invent segments.
- If the text contains no flights, return {"name":"","starts_at":"","segments":[]}.
- Use the year from the text; if absent, assume the next occurrence of that date.`

// ParseItinerary decodes a model response into an Itinerary, tolerating
// markdown fences and surrounding prose.
func ParseItinerary(raw string) (Itinerary, error) {
	raw = strings.TrimSpace(raw)
	if start := strings.Index(raw, "{"); start > 0 {
		raw = raw[start:]
	}
	if end := strings.LastIndex(raw, "}"); end >= 0 && end < len(raw)-1 {
		raw = raw[:end+1]
	}
	var itinerary Itinerary
	if err := json.Unmarshal([]byte(raw), &itinerary); err != nil {
		return Itinerary{}, errors.New("the assistant returned an unreadable itinerary")
	}
	if len(itinerary.Segments) == 0 {
		return Itinerary{}, ErrNoItinerary
	}
	return itinerary, nil
}

// ToCreateTrip converts the extraction into the trips input model. Unparsable
// timestamps degrade to empty values instead of failing the import.
func (i Itinerary) ToCreateTrip() domain.CreateTrip {
	input := domain.CreateTrip{
		Name:     strings.TrimSpace(i.Name),
		StartsAt: parseFlexibleTime(i.StartsAt),
	}
	for _, segment := range i.Segments {
		input.Segments = append(input.Segments, domain.TripSegment{
			FlightNumber:     segment.FlightNumber,
			DepartureIATA:    segment.DepartureIATA,
			ArrivalIATA:      segment.ArrivalIATA,
			DepartsAt:        parseFlexibleTime(segment.DepartsAt),
			ArrivesAt:        parseFlexibleTime(segment.ArrivesAt),
			BookingReference: segment.BookingReference,
			Notes:            segment.Notes,
		})
	}
	if input.Name == "" {
		input.Name = fallbackTripName(input.Segments)
	}
	if input.StartsAt.IsZero() && len(input.Segments) > 0 {
		input.StartsAt = input.Segments[0].DepartsAt
	}
	return input
}

func parseFlexibleTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339,
		"2006-01-02T15:04",
		"2006-01-02 15:04",
		"2006-01-02",
	} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

func fallbackTripName(segments []domain.TripSegment) string {
	if len(segments) == 0 {
		return "Imported trip"
	}
	first := segments[0]
	if first.DepartureIATA != "" && first.ArrivalIATA != "" {
		return first.DepartureIATA + " to " + first.ArrivalIATA
	}
	return "Trip on " + first.FlightNumber
}
