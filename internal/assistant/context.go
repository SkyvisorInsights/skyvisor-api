package assistant

import (
	"fmt"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

const groundedSystemPrompt = `You are SkyVisor, a concise travel disruption co-pilot.
Use only the trip facts provided in the context block. Never invent live status, gates, or times that are not listed.
When a connection is tight or miss_likely, say so clearly and give practical next steps (talk to the airline, rebook options, buffer times).
Prefer short structured answers: risk, why, what to do next. Keep replies under 180 words.`

// BuildTripContext renders a grounded prompt block for the travel assistant.
func BuildTripContext(trip domain.Trip) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Trip: %s (id %s)\n", trip.Name, trip.ID)
	if !trip.StartsAt.IsZero() {
		fmt.Fprintf(&b, "Starts: %s\n", trip.StartsAt.UTC().Format(time.RFC3339))
	}
	b.WriteString("Segments:\n")
	for i, segment := range trip.Segments {
		fmt.Fprintf(&b, "%d) %s", i+1, segment.FlightNumber)
		route := segment.DepartureIATA
		if segment.Live != nil && segment.Live.DepartureIATA != "" {
			route = segment.Live.DepartureIATA
		}
		arr := segment.ArrivalIATA
		if segment.Live != nil && segment.Live.ArrivalIATA != "" {
			arr = segment.Live.ArrivalIATA
		}
		if route != "" || arr != "" {
			fmt.Fprintf(&b, " %s→%s", empty(route, "???"), empty(arr, "???"))
		}
		if !segment.DepartsAt.IsZero() {
			fmt.Fprintf(&b, " departs %s", segment.DepartsAt.UTC().Format(time.RFC3339))
		}
		if !segment.ArrivesAt.IsZero() {
			fmt.Fprintf(&b, " arrives %s", segment.ArrivesAt.UTC().Format(time.RFC3339))
		}
		if segment.Live != nil {
			fmt.Fprintf(&b, " | live status=%s", segment.Live.Status)
			if segment.Live.DepartureDelayMinutes != nil {
				fmt.Fprintf(&b, " dep_delay=%dmin", *segment.Live.DepartureDelayMinutes)
			}
			if segment.Live.DepartureGate != "" {
				fmt.Fprintf(&b, " dep_gate=%s", segment.Live.DepartureGate)
			}
			if segment.Live.ArrivalGate != "" {
				fmt.Fprintf(&b, " arr_gate=%s", segment.Live.ArrivalGate)
			}
			if !segment.Live.EstimatedDeparture.IsZero() {
				fmt.Fprintf(&b, " etd=%s", segment.Live.EstimatedDeparture.UTC().Format(time.RFC3339))
			}
			if !segment.Live.EstimatedArrival.IsZero() {
				fmt.Fprintf(&b, " eta=%s", segment.Live.EstimatedArrival.UTC().Format(time.RFC3339))
			}
		}
		if segment.ConnectionRisk != "" {
			fmt.Fprintf(&b, " | connection_risk=%s", segment.ConnectionRisk)
		}
		b.WriteByte('\n')
	}
	if len(trip.Connections) > 0 {
		b.WriteString("Connections:\n")
		for _, c := range trip.Connections {
			fmt.Fprintf(&b, "- %s → %s: risk=%s layover=%dmin (%s)\n",
				c.FromFlight, c.ToFlight, c.Risk, c.LayoverMinutes, c.Reason)
		}
	}
	return b.String()
}

func empty(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
