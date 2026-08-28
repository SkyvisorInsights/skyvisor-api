package situation

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// recordingBroadcaster captures what the scheduler would have put on the wire.
type recordingBroadcaster struct {
	mu     sync.Mutex
	events []domain.StreamEvent
}

func (r *recordingBroadcaster) Broadcast(event domain.StreamEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recordingBroadcaster) typed(name string) []domain.StreamEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []domain.StreamEvent
	for _, event := range r.events {
		if event.Type == name {
			out = append(out, event)
		}
	}
	return out
}

func severePoint(layerID, sourceID, fingerprint string, score int, at time.Time) Observation {
	observation := point(layerID, sourceID, fingerprint, at)
	observation.SeverityScore = score
	observation.Severity = SeveritySevere
	observation.Headline = "Red alert in " + sourceID
	return observation
}

func TestSchedulerAnnouncesAChangedLayer(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := scripted("gdacs", time.Minute)
	collector.observed = func(int) []Observation {
		return []Observation{point("gdacs", "a", "fp-a", now)}
	}

	broadcaster := &recordingBroadcaster{}
	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Broadcaster = broadcaster

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	updates := broadcaster.typed("situation.layer.updated")
	if len(updates) != 1 {
		t.Fatalf("got %d update events, want 1", len(updates))
	}
	// The client refreshes only the layer that moved, so the payload has to say
	// which one and how much.
	if updates[0].Situation == nil || updates[0].Situation.Layer != "gdacs" {
		t.Errorf("payload = %+v", updates[0].Situation)
	}
	if updates[0].Situation.Added != 1 {
		t.Errorf("Added = %d, want 1", updates[0].Situation.Added)
	}
}

func TestSchedulerSaysNothingWhenNothingChanged(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := scripted("gdacs", time.Minute)
	collector.observed = func(int) []Observation {
		return []Observation{point("gdacs", "a", "fp-a", now)}
	}

	broadcaster := &recordingBroadcaster{}
	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Broadcaster = broadcaster

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	scheduler.now = func() time.Time { return now.Add(2 * time.Minute) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}

	// An unchanged poll is the common case. Announcing it would wake every
	// connected browser every few minutes to refetch data it already has.
	if got := len(broadcaster.typed("situation.layer.updated")); got != 1 {
		t.Errorf("got %d update events across two cycles, want 1", got)
	}
}

func TestSchedulerThrottlesRepeatedUpdatesToOneLayer(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	call := 0
	collector := scripted("sigmet.intl", time.Second)
	collector.observed = func(c int) []Observation {
		call = c
		return []Observation{point("sigmet.intl", "a", "fp-"+string(rune('a'+c)), now)}
	}

	broadcaster := &recordingBroadcaster{}
	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Broadcaster = broadcaster

	// Three cycles a few seconds apart, each genuinely changing the layer.
	for offset := range 3 {
		scheduler.now = func() time.Time { return now.Add(time.Duration(offset*5) * time.Second) }
		if err := scheduler.RunOnce(context.Background()); err != nil {
			t.Fatalf("cycle %d: %v", offset, err)
		}
	}
	if call == 0 {
		t.Fatal("the collector never ran")
	}

	// A SIGMET refresh touches a hundred rows and can happen every few
	// seconds. Announcing each one turns a busy layer into a fan-out storm
	// across every connected browser.
	if got := len(broadcaster.typed("situation.layer.updated")); got != 1 {
		t.Errorf("got %d update events within the throttle window, want 1", got)
	}

	// Past the window it announces again, or a layer that keeps changing would
	// go silent forever.
	scheduler.now = func() time.Time { return now.Add(30 * time.Second) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("fourth cycle: %v", err)
	}
	if got := len(broadcaster.typed("situation.layer.updated")); got != 2 {
		t.Errorf("got %d update events after the window elapsed, want 2", got)
	}
}

func TestSchedulerThrottlesEachLayerSeparately(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	first := scripted("gdacs", time.Second)
	first.observed = func(int) []Observation { return []Observation{point("gdacs", "a", "fp-a", now)} }
	second := scripted("eonet", time.Second)
	second.observed = func(int) []Observation { return []Observation{point("eonet", "b", "fp-b", now)} }

	broadcaster := &recordingBroadcaster{}
	scheduler := NewScheduler(NewRegistry(first, second), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Broadcaster = broadcaster

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	// A chatty layer must not silence a quiet one.
	if got := len(broadcaster.typed("situation.layer.updated")); got != 2 {
		t.Errorf("got %d update events, want one per layer", got)
	}
}

func TestSchedulerRaisesAnAlertForANewSevereObservation(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := scripted("gdacs", time.Minute)
	collector.observed = func(c int) []Observation {
		// The first poll establishes the layer; alerts are suppressed there so
		// a cold start does not announce a world that had not changed.
		if c == 1 {
			return []Observation{point("gdacs", "mild", "fp-mild", now)}
		}
		return []Observation{
			point("gdacs", "mild", "fp-mild", now),
			severePoint("gdacs", "bad", "fp-bad", 95, now),
		}
	}

	broadcaster := &recordingBroadcaster{}
	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Broadcaster = broadcaster

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	scheduler.now = func() time.Time { return now.Add(2 * time.Minute) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}

	alerts := broadcaster.typed("situation.alert")
	if len(alerts) != 1 {
		t.Fatalf("got %d alerts, want 1", len(alerts))
	}
	// An alert interrupts someone, so it must name the thing worth interrupting
	// them about rather than the last row written.
	if alerts[0].Situation.Headline != "Red alert in bad" {
		t.Errorf("Headline = %q", alerts[0].Situation.Headline)
	}
	if alerts[0].Situation.Score < 70 {
		t.Errorf("Score = %d", alerts[0].Situation.Score)
	}
}

func TestSchedulerDoesNotAlertOnRoutineObservations(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := scripted("eonet", time.Minute)
	collector.observed = func(int) []Observation {
		return []Observation{point("eonet", "a", "fp-a", now)}
	}

	broadcaster := &recordingBroadcaster{}
	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Broadcaster = broadcaster

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// Most of what arrives is routine. An alert that fires for everything is
	// one people learn to ignore.
	if got := len(broadcaster.typed("situation.alert")); got != 0 {
		t.Errorf("got %d alerts for a routine batch, want 0", got)
	}
}

func TestSchedulerDoesNotRealertForARevisedObservation(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := scripted("gdacs", time.Minute)
	collector.observed = func(c int) []Observation {
		switch c {
		case 1:
			// Establish the layer with something routine.
			return []Observation{point("gdacs", "calm", "fp-calm", now)}
		case 2:
			// The disaster arrives. This is the one alert.
			return []Observation{
				point("gdacs", "calm", "fp-calm", now),
				severePoint("gdacs", "bad", "fp-bad", 95, now),
			}
		default:
			// Same event, revised assessment: an update, not an arrival.
			revised := severePoint("gdacs", "bad", "fp-bad-revised", 95, now)
			return []Observation{point("gdacs", "calm", "fp-calm", now), revised}
		}
	}

	broadcaster := &recordingBroadcaster{}
	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.Broadcaster = broadcaster

	for cycle := range 3 {
		scheduler.now = func() time.Time { return now.Add(time.Duration(cycle*2) * time.Minute) }
		if err := scheduler.RunOnce(context.Background()); err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
	}

	// A cyclone being re-assessed every hour is one event. Alerting on each
	// revision would make a single storm interrupt someone all day.
	if got := len(broadcaster.typed("situation.alert")); got != 1 {
		t.Errorf("got %d alerts, want 1 for one arriving event", got)
	}
}

func TestSchedulerAnnouncesNewsSeparately(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := scripted("news.gdelt", time.Minute)
	collector.descriptor.Kind = KindNews
	collector.descriptor.Category = CategoryNews
	collector.descriptor.Geometry = GeometryNone
	collector.observed = func(int) []Observation {
		item := point("news.gdelt", "n1", "fp-n1", now)
		item.Category = CategoryNews
		return []Observation{item}
	}

	broadcaster := &recordingBroadcaster{}
	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Broadcaster = broadcaster

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	// The rail and the map refresh independently. One event type for both would
	// have every new story redraw the globe.
	if got := len(broadcaster.typed("situation.news")); got != 1 {
		t.Errorf("got %d news events, want 1", got)
	}
	if got := len(broadcaster.typed("situation.layer.updated")); got != 0 {
		t.Errorf("a news layer also raised %d map updates", got)
	}
}

func TestSchedulerRunsWithoutABroadcaster(t *testing.T) {
	// Nothing requires SSE. A deployment with no hub wired must still poll.
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := scripted("gdacs", time.Minute)
	collector.observed = func(int) []Observation { return []Observation{point("gdacs", "a", "fp-a", now)} }

	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return now }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if collector.calls.Load() != 1 {
		t.Error("the collector did not run without a broadcaster")
	}
}

func TestSchedulerDoesNotAlertOnItsFirstPollOfALayer(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := scripted("gdacs", time.Minute)
	collector.observed = func(int) []Observation {
		return []Observation{
			severePoint("gdacs", "one", "fp-one", 95, now),
			severePoint("gdacs", "two", "fp-two", 90, now),
		}
	}

	broadcaster := &recordingBroadcaster{}
	store := NewMemoryStore()
	scheduler := NewScheduler(NewRegistry(collector), store)
	scheduler.now = func() time.Time { return now }
	scheduler.Broadcaster = broadcaster

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}

	// On a cold start every observation is new, including disasters that have
	// been running for a week. Alerting on them says "we just booted", not
	// "something happened", and a deploy would fire a burst of alerts about a
	// world that had not changed.
	if got := len(broadcaster.typed("situation.alert")); got != 0 {
		t.Errorf("got %d alerts on the first poll of a layer, want 0", got)
	}
	// The layer still announces, so a client that connects after boot draws
	// the data.
	if got := len(broadcaster.typed("situation.layer.updated")); got != 1 {
		t.Errorf("got %d update events, want 1", got)
	}
}

func TestSchedulerAlertsOnceALayerIsEstablished(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	call := 0
	collector := scripted("gdacs", time.Minute)
	collector.observed = func(c int) []Observation {
		call = c
		if c == 1 {
			return []Observation{point("gdacs", "calm", "fp-calm", now)}
		}
		return []Observation{
			point("gdacs", "calm", "fp-calm", now),
			severePoint("gdacs", "new-disaster", "fp-new", 95, now),
		}
	}

	broadcaster := &recordingBroadcaster{}
	scheduler := NewScheduler(NewRegistry(collector), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Broadcaster = broadcaster

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	scheduler.now = func() time.Time { return now.Add(2 * time.Minute) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if call < 2 {
		t.Fatalf("the collector ran %d times", call)
	}

	// Something genuinely arriving into an established layer is exactly what an
	// alert is for.
	alerts := broadcaster.typed("situation.alert")
	if len(alerts) != 1 {
		t.Fatalf("got %d alerts, want 1", len(alerts))
	}
	if alerts[0].Situation.Headline != "Red alert in new-disaster" {
		t.Errorf("Headline = %q", alerts[0].Situation.Headline)
	}
}
