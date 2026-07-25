package watches

import (
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func TestDiffEventTypeAndSnapshotEqual(t *testing.T) {
	t.Parallel()
	delay := 12
	previous := &domain.Flight{Number: "TP1363", Status: "scheduled", DepartureGate: "A1"}
	current := &domain.Flight{Number: "TP1363", Status: "scheduled", DepartureGate: "B2"}
	if got := DiffEventType(previous, current); got != "gate.changed" {
		t.Fatalf("DiffEventType() = %q, want gate.changed", got)
	}
	delayed := &domain.Flight{Number: "TP1363", Status: "scheduled", DepartureDelayMinutes: &delay}
	if got := DiffEventType(previous, delayed); got != "flight.delayed" {
		t.Fatalf("DiffEventType(delay) = %q", got)
	}
	cancelled := &domain.Flight{Number: "TP1363", Status: "cancelled"}
	if got := DiffEventType(previous, cancelled); got != "flight.cancelled" {
		t.Fatalf("DiffEventType(cancel) = %q", got)
	}
	if SnapshotEqual(previous, current) {
		t.Fatal("expected snapshots to differ")
	}
	same := *previous
	if !SnapshotEqual(previous, &same) {
		t.Fatal("expected identical snapshots")
	}
	if msg := EventMessage("gate.changed", *current); msg == "" {
		t.Fatal("expected event message")
	}
	_ = time.Now()
}
