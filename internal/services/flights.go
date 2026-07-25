package services

import (
	"context"

	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// Flights is the shared flight business façade used by HTTP handlers (and later jobs/MCP).
type Flights struct {
	source aviation.Source
}

func NewFlights(source aviation.Source) *Flights {
	return &Flights{source: source}
}

func (s *Flights) Get(ctx context.Context, number string) (domain.Flight, error) {
	return s.source.Flight(ctx, number)
}

func (s *Flights) List(ctx context.Context, q aviation.ListQuery) ([]domain.Flight, error) {
	if lister, ok := s.source.(aviation.FlightLister); ok {
		return lister.ListFlights(ctx, q)
	}
	return nil, aviation.ErrUnavailable
}
