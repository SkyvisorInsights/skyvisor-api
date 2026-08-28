package events

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

func drain(t *testing.T, ch chan []byte) string {
	t.Helper()
	select {
	case frame := <-ch:
		return string(frame)
	case <-time.After(time.Second):
		t.Fatal("no frame arrived")
		return ""
	}
}

func TestPublishReachesOnlyTheNamedAccount(t *testing.T) {
	hub := NewHub()
	alice := hub.Subscribe("alice")
	bob := hub.Subscribe("bob")
	defer hub.Unsubscribe("alice", alice)
	defer hub.Unsubscribe("bob", bob)

	hub.Publish(domain.StreamEvent{Type: "flight.updated", AccountID: "alice"})

	if !strings.Contains(drain(t, alice), "flight.updated") {
		t.Error("alice did not receive her own event")
	}
	// One account's flight data must never reach another's stream.
	select {
	case frame := <-bob:
		t.Errorf("bob received another account's event: %s", frame)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestBroadcastReachesEverySubscriber(t *testing.T) {
	hub := NewHub()
	alice := hub.Subscribe("alice")
	bob := hub.Subscribe("bob")
	defer hub.Unsubscribe("alice", alice)
	defer hub.Unsubscribe("bob", bob)

	// Situation data describes the world, not an account. Publishing it per
	// account would mean either N copies or a magic account ID that every
	// subscriber has to know to ask for.
	hub.Broadcast(domain.StreamEvent{Type: "situation.alert"})

	if !strings.Contains(drain(t, alice), "situation.alert") {
		t.Error("alice did not receive the broadcast")
	}
	if !strings.Contains(drain(t, bob), "situation.alert") {
		t.Error("bob did not receive the broadcast")
	}
}

func TestBroadcastReachesSeveralStreamsOnOneAccount(t *testing.T) {
	hub := NewHub()
	firstTab := hub.Subscribe("alice")
	secondTab := hub.Subscribe("alice")
	defer hub.Unsubscribe("alice", firstTab)
	defer hub.Unsubscribe("alice", secondTab)

	// One person with the page open twice is the normal case, not an edge one.
	hub.Broadcast(domain.StreamEvent{Type: "situation.news"})

	if !strings.Contains(drain(t, firstTab), "situation.news") {
		t.Error("the first tab missed the broadcast")
	}
	if !strings.Contains(drain(t, secondTab), "situation.news") {
		t.Error("the second tab missed the broadcast")
	}
}

func TestBroadcastDropsForASlowClientRatherThanBlocking(t *testing.T) {
	hub := NewHub()
	slow := hub.Subscribe("slow")
	fast := hub.Subscribe("fast")
	defer hub.Unsubscribe("slow", slow)
	defer hub.Unsubscribe("fast", fast)

	// Fill the slow subscriber's buffer without reading any of it.
	for range 64 {
		hub.Broadcast(domain.StreamEvent{Type: "situation.layer.updated"})
	}

	// A client that has stopped reading must not stall ingestion. The
	// scheduler calls this while holding no locks it can afford to hold.
	done := make(chan struct{})
	go func() {
		hub.Broadcast(domain.StreamEvent{Type: "situation.alert"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Broadcast blocked on a subscriber that stopped reading")
	}
}

func TestBroadcastStampsTheTime(t *testing.T) {
	hub := NewHub()
	stream := hub.Subscribe("alice")
	defer hub.Unsubscribe("alice", stream)

	hub.Broadcast(domain.StreamEvent{Type: "situation.news"})

	frame := drain(t, stream)
	_, payload, found := strings.Cut(frame, "data: ")
	if !found {
		t.Fatalf("frame has no data line: %q", frame)
	}

	var event domain.StreamEvent
	if err := json.Unmarshal([]byte(strings.TrimSpace(payload)), &event); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// The client orders and de-duplicates on this; a zero time makes every
	// event look simultaneous.
	if event.At.IsZero() {
		t.Error("At is zero")
	}
}

func TestBroadcastCarriesTheSituationDelta(t *testing.T) {
	hub := NewHub()
	stream := hub.Subscribe("alice")
	defer hub.Unsubscribe("alice", stream)

	hub.Broadcast(domain.StreamEvent{
		Type: "situation.layer.updated",
		Situation: &domain.SituationDelta{
			Layer: "gdacs", Added: 3, Updated: 1, Removed: 2,
			MaxSeverity: "severe", Headline: "Red cyclone alert",
		},
	})

	frame := drain(t, stream)
	_, payload, _ := strings.Cut(frame, "data: ")

	var event domain.StreamEvent
	if err := json.Unmarshal([]byte(strings.TrimSpace(payload)), &event); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if event.Situation == nil {
		t.Fatal("Situation is nil")
	}
	// The client refreshes only the layer that moved rather than everything,
	// so the payload has to say which one.
	if event.Situation.Layer != "gdacs" {
		t.Errorf("Layer = %q", event.Situation.Layer)
	}
	if event.Situation.Added != 3 || event.Situation.Removed != 2 {
		t.Errorf("counts = %+v", event.Situation)
	}
	if event.Situation.Headline != "Red cyclone alert" {
		t.Errorf("Headline = %q", event.Situation.Headline)
	}
}

func TestBroadcastToNobodyIsHarmless(t *testing.T) {
	// The scheduler runs whether or not anyone has the page open.
	NewHub().Broadcast(domain.StreamEvent{Type: "situation.news"})
}
