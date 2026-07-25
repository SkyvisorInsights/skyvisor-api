package services

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// Analytics builds performance reports from provider flight samples.
type Analytics struct {
	flights *Flights
}

func NewAnalytics(source aviation.Source) *Analytics {
	return &Analytics{flights: NewFlights(source)}
}

// BuildReport aggregates flights for the caller's plan window.
func (a *Analytics) BuildReport(ctx context.Context, plan domain.Plan, q domain.AnalyticsQuery) (domain.AnalyticsReport, error) {
	entWindow := domain.FreeAnalyticsWindowDays
	canExport := false
	routeLimit := 5
	if domain.IsPaidPlan(plan) {
		entWindow = domain.ProAnalyticsWindowDays
		canExport = true
		routeLimit = 20
	}

	window := q.WindowDays
	if window <= 0 {
		window = entWindow
	}
	capped := false
	if window > entWindow {
		window = entWindow
		capped = true
	}

	airline := strings.ToUpper(strings.TrimSpace(q.Airline))
	airport := strings.ToUpper(strings.TrimSpace(q.Airport))
	if airline == "" && airport == "" {
		return domain.AnalyticsReport{}, ErrAnalyticsFilterRequired
	}

	limit := q.Limit
	if limit <= 0 {
		limit = 80
	}
	if limit > 100 {
		limit = 100
	}

	var sample []domain.Flight
	if airline != "" {
		flights, err := a.flights.List(ctx, aviation.ListQuery{Airline: airline, Limit: limit})
		if err != nil {
			return domain.AnalyticsReport{}, err
		}
		sample = append(sample, flights...)
	}
	if airport != "" {
		deps, err := a.flights.List(ctx, aviation.ListQuery{DepIATA: airport, Limit: limit})
		if err != nil {
			return domain.AnalyticsReport{}, err
		}
		arrs, err := a.flights.List(ctx, aviation.ListQuery{ArrIATA: airport, Limit: limit})
		if err != nil {
			return domain.AnalyticsReport{}, err
		}
		sample = append(sample, deps...)
		sample = append(sample, arrs...)
	}
	sample = dedupeFlights(sample)
	if airline != "" {
		sample = filterAirline(sample, airline)
	}
	if airport != "" {
		sample = filterAirport(sample, airport)
	}

	summary, routes, airports := aggregate(sample, routeLimit)
	return domain.AnalyticsReport{
		WindowDays:   window,
		WindowCapped: capped,
		Plan:         plan,
		CanExport:    canExport,
		Airline:      airline,
		Airport:      airport,
		Summary:      summary,
		Routes:       routes,
		Airports:     airports,
		SampleSize:   len(sample),
		GeneratedAt:  time.Now().UTC(),
	}, nil
}

// WriteCSV exports the report summary + busiest routes for Pro accounts.
func (a *Analytics) WriteCSV(w io.Writer, report domain.AnalyticsReport) error {
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"section", "key", "value"})
	rows := [][]string{
		{"meta", "window_days", fmt.Sprintf("%d", report.WindowDays)},
		{"meta", "plan", string(report.Plan)},
		{"meta", "airline", report.Airline},
		{"meta", "airport", report.Airport},
		{"meta", "sample_size", fmt.Sprintf("%d", report.SampleSize)},
		{"meta", "generated_at", report.GeneratedAt.Format(time.RFC3339)},
		{"summary", "flight_count", fmt.Sprintf("%d", report.Summary.FlightCount)},
		{"summary", "on_time_count", fmt.Sprintf("%d", report.Summary.OnTimeCount)},
		{"summary", "delayed_count", fmt.Sprintf("%d", report.Summary.DelayedCount)},
		{"summary", "cancelled_count", fmt.Sprintf("%d", report.Summary.CancelledCount)},
		{"summary", "on_time_percent", fmt.Sprintf("%.1f", report.Summary.OnTimePercent)},
		{"summary", "avg_departure_delay_minutes", fmt.Sprintf("%.1f", report.Summary.AvgDepartureDelayMinutes)},
		{"summary", "avg_arrival_delay_minutes", fmt.Sprintf("%.1f", report.Summary.AvgArrivalDelayMinutes)},
	}
	for _, row := range rows {
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	for _, route := range report.Routes {
		key := route.DepartureIATA + "-" + route.ArrivalIATA
		if err := cw.Write([]string{
			"route",
			key,
			fmt.Sprintf("flights=%d;avg_delay=%.1f;on_time=%.1f", route.Flights, route.AvgDelayMinutes, route.OnTimePercent),
		}); err != nil {
			return err
		}
	}
	for _, ap := range report.Airports {
		if err := cw.Write([]string{
			"airport",
			ap.IATA,
			fmt.Sprintf("departures=%d;arrivals=%d;avg_delay=%.1f", ap.Departures, ap.Arrivals, ap.AvgDelayMinutes),
		}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

func aggregate(flights []domain.Flight, routeLimit int) (domain.AnalyticsSummary, []domain.RouteStat, []domain.AirportStat) {
	summary := domain.AnalyticsSummary{FlightCount: len(flights)}
	var depDelaySum, arrDelaySum float64
	var depDelayN, arrDelayN int

	type routeAgg struct {
		flights int
		delay   float64
		onTime  int
	}
	type apAgg struct {
		deps, arrs int
		delay      float64
		delayN     int
	}
	routes := map[string]*routeAgg{}
	airports := map[string]*apAgg{}

	for _, f := range flights {
		cancelled := strings.EqualFold(f.Status, "cancelled")
		delayed := delayMinutes(f.DepartureDelayMinutes) >= 15 || delayMinutes(f.ArrivalDelayMinutes) >= 15
		switch {
		case cancelled:
			summary.CancelledCount++
		case delayed:
			summary.DelayedCount++
		default:
			summary.OnTimeCount++
		}
		if f.DepartureDelayMinutes != nil {
			depDelaySum += float64(*f.DepartureDelayMinutes)
			depDelayN++
		}
		if f.ArrivalDelayMinutes != nil {
			arrDelaySum += float64(*f.ArrivalDelayMinutes)
			arrDelayN++
		}

		if f.DepartureIATA != "" && f.ArrivalIATA != "" {
			key := f.DepartureIATA + "|" + f.ArrivalIATA
			r := routes[key]
			if r == nil {
				r = &routeAgg{}
				routes[key] = r
			}
			r.flights++
			r.delay += math.Max(float64(delayMinutes(f.DepartureDelayMinutes)), float64(delayMinutes(f.ArrivalDelayMinutes)))
			if !cancelled && !delayed {
				r.onTime++
			}
		}
		if f.DepartureIATA != "" {
			ap := airports[f.DepartureIATA]
			if ap == nil {
				ap = &apAgg{}
				airports[f.DepartureIATA] = ap
			}
			ap.deps++
			if f.DepartureDelayMinutes != nil {
				ap.delay += float64(*f.DepartureDelayMinutes)
				ap.delayN++
			}
		}
		if f.ArrivalIATA != "" {
			ap := airports[f.ArrivalIATA]
			if ap == nil {
				ap = &apAgg{}
				airports[f.ArrivalIATA] = ap
			}
			ap.arrs++
			if f.ArrivalDelayMinutes != nil {
				ap.delay += float64(*f.ArrivalDelayMinutes)
				ap.delayN++
			}
		}
	}

	if summary.FlightCount > 0 {
		summary.OnTimePercent = round1(100 * float64(summary.OnTimeCount) / float64(summary.FlightCount))
	}
	if depDelayN > 0 {
		summary.AvgDepartureDelayMinutes = round1(depDelaySum / float64(depDelayN))
	}
	if arrDelayN > 0 {
		summary.AvgArrivalDelayMinutes = round1(arrDelaySum / float64(arrDelayN))
	}

	routeStats := make([]domain.RouteStat, 0, len(routes))
	for key, r := range routes {
		parts := strings.Split(key, "|")
		stat := domain.RouteStat{
			DepartureIATA:   parts[0],
			ArrivalIATA:     parts[1],
			Flights:         r.flights,
			AvgDelayMinutes: round1(r.delay / float64(r.flights)),
		}
		if r.flights > 0 {
			stat.OnTimePercent = round1(100 * float64(r.onTime) / float64(r.flights))
		}
		routeStats = append(routeStats, stat)
	}
	sort.Slice(routeStats, func(i, j int) bool {
		if routeStats[i].Flights == routeStats[j].Flights {
			return routeStats[i].DepartureIATA < routeStats[j].DepartureIATA
		}
		return routeStats[i].Flights > routeStats[j].Flights
	})
	if len(routeStats) > routeLimit {
		routeStats = routeStats[:routeLimit]
	}

	airportStats := make([]domain.AirportStat, 0, len(airports))
	for iata, ap := range airports {
		stat := domain.AirportStat{IATA: iata, Departures: ap.deps, Arrivals: ap.arrs}
		if ap.delayN > 0 {
			stat.AvgDelayMinutes = round1(ap.delay / float64(ap.delayN))
		}
		airportStats = append(airportStats, stat)
	}
	sort.Slice(airportStats, func(i, j int) bool {
		ti, tj := airportStats[i].Departures+airportStats[i].Arrivals, airportStats[j].Departures+airportStats[j].Arrivals
		if ti == tj {
			return airportStats[i].IATA < airportStats[j].IATA
		}
		return ti > tj
	})
	if len(airportStats) > routeLimit {
		airportStats = airportStats[:routeLimit]
	}

	return summary, routeStats, airportStats
}

func delayMinutes(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func dedupeFlights(in []domain.Flight) []domain.Flight {
	seen := map[string]struct{}{}
	out := make([]domain.Flight, 0, len(in))
	for _, f := range in {
		key := strings.ToUpper(f.Number) + "|" + f.DepartureIATA + "|" + f.ArrivalIATA + "|" + f.Status
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, f)
	}
	return out
}

func filterAirline(in []domain.Flight, airline string) []domain.Flight {
	out := make([]domain.Flight, 0, len(in))
	for _, f := range in {
		if strings.HasPrefix(strings.ToUpper(f.Number), airline) {
			out = append(out, f)
		}
	}
	return out
}

func filterAirport(in []domain.Flight, airport string) []domain.Flight {
	out := make([]domain.Flight, 0, len(in))
	for _, f := range in {
		if strings.EqualFold(f.DepartureIATA, airport) || strings.EqualFold(f.ArrivalIATA, airport) {
			out = append(out, f)
		}
	}
	return out
}
