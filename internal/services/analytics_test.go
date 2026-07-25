package services

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestAnalyticsBuildReportCapsFreeWindow(t *testing.T) {
	t.Parallel()
	d15 := 20
	source := aviation.StaticSource{
		Flights: map[string]domain.Flight{
			"TP1": {Number: "TP1", Status: "landed", DepartureIATA: "LIS", ArrivalIATA: "OPO", DepartureDelayMinutes: &d15},
			"TP2": {Number: "TP2", Status: "landed", DepartureIATA: "LIS", ArrivalIATA: "MAD"},
			"TP3": {Number: "TP3", Status: "cancelled", DepartureIATA: "OPO", ArrivalIATA: "LIS"},
		},
	}
	svc := NewAnalytics(source)
	report, err := svc.BuildReport(context.Background(), domain.PlanFree, domain.AnalyticsQuery{
		Airline:    "TP",
		WindowDays: 30,
	})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if !report.WindowCapped || report.WindowDays != domain.FreeAnalyticsWindowDays {
		t.Fatalf("window = %#v", report)
	}
	if report.CanExport {
		t.Fatal("free plan should not export")
	}
	if report.Summary.FlightCount != 3 || report.Summary.DelayedCount != 1 || report.Summary.CancelledCount != 1 {
		t.Fatalf("summary = %#v", report.Summary)
	}
	if len(report.Routes) == 0 {
		t.Fatal("expected routes")
	}
}

func TestAnalyticsCSVRequiresProSemantics(t *testing.T) {
	t.Parallel()
	svc := NewAnalytics(aviation.StaticSource{
		Flights: map[string]domain.Flight{
			"BA1": {Number: "BA1", Status: "landed", DepartureIATA: "LHR", ArrivalIATA: "CDG"},
		},
	})
	report, err := svc.BuildReport(context.Background(), domain.PlanPro, domain.AnalyticsQuery{Airline: "BA", WindowDays: 14})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if !report.CanExport || report.WindowDays != 14 || report.WindowCapped {
		t.Fatalf("pro report = %#v", report)
	}
	var buf bytes.Buffer
	if err := svc.WriteCSV(&buf, report); err != nil {
		t.Fatalf("WriteCSV: %v", err)
	}
	if !strings.Contains(buf.String(), "on_time_percent") {
		t.Fatalf("csv = %s", buf.String())
	}
}
