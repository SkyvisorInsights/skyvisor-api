package services

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

var iataCodePattern = regexp.MustCompile(`^[A-Za-z]{3}$`)

// AirportBoardQuery selects which sides of the board to load.
type AirportBoardQuery struct {
	IATA      string
	Direction string // arrivals | departures | both (default)
	Status    string
	Limit     int
}

// AirportBoard returns arrivals and/or departures for one airport via the
// aviation provider (ListFlights with arr_iata / dep_iata).
func (s *Flights) AirportBoard(ctx context.Context, q AirportBoardQuery) (domain.AirportBoard, error) {
	iata := strings.ToUpper(strings.TrimSpace(q.IATA))
	if !iataCodePattern.MatchString(iata) {
		return domain.AirportBoard{}, ErrInvalidAirport
	}
	direction := strings.ToLower(strings.TrimSpace(q.Direction))
	if direction == "" {
		direction = "both"
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 40
	}
	if limit > 100 {
		limit = 100
	}

	board := domain.AirportBoard{
		IATA:        iata,
		Arrivals:    []domain.Flight{},
		Departures:  []domain.Flight{},
		GeneratedAt: time.Now().UTC(),
	}

	switch direction {
	case "arrivals":
		flights, err := s.List(ctx, aviation.ListQuery{ArrIATA: iata, Status: q.Status, Limit: limit})
		if err != nil {
			return domain.AirportBoard{}, err
		}
		board.Arrivals = flights
	case "departures":
		flights, err := s.List(ctx, aviation.ListQuery{DepIATA: iata, Status: q.Status, Limit: limit})
		if err != nil {
			return domain.AirportBoard{}, err
		}
		board.Departures = flights
	case "both":
		arrivals, err := s.List(ctx, aviation.ListQuery{ArrIATA: iata, Status: q.Status, Limit: limit})
		if err != nil {
			return domain.AirportBoard{}, err
		}
		departures, err := s.List(ctx, aviation.ListQuery{DepIATA: iata, Status: q.Status, Limit: limit})
		if err != nil {
			return domain.AirportBoard{}, err
		}
		board.Arrivals = arrivals
		board.Departures = departures
	default:
		return domain.AirportBoard{}, ErrInvalidDirection
	}
	return board, nil
}
