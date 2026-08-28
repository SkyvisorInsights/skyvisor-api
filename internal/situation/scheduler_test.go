package situation

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

type scriptedCollector struct {
	descriptor Descriptor
	calls      atomic.Int32
	err        error
	observed   func(call int) []Observation
}

func (s *scriptedCollector) Descriptor() Descriptor { return s.descriptor }

func (s *scriptedCollector) Collect(context.Context, State) (Batch, error) {
	call := int(s.calls.Add(1))
	if s.err != nil {
		return Batch{}, s.err
	}
	observations := []Observation{}
	if s.observed != nil {
		observations = s.observed(call)
	}
	return Batch{LayerID: s.descriptor.LayerID, Observations: observations}, nil
}

func scripted(layerID string, interval time.Duration) *scriptedCollector {
	return &scriptedCollector{descriptor: Descriptor{
		LayerID: layerID, Label: layerID,
		Category: CategoryHazard, Kind: KindMap, Geometry: GeometryPoint,
		Provider: "test", Interval: interval, MinPlan: domain.PlanFree,
		Available: true, Attribution: "Test Provider", Licence: "public-domain",
	}}
}

func point(layerID, sourceID, fingerprint string, at time.Time) Observation {
	return Observation{
		LayerID: layerID, SourceID: sourceID, Fingerprint: fingerprint,
		Category: CategoryHazard, Severity: SeverityWarning, SeverityScore: 60,
		Headline:   sourceID,
		Geometry:   json.RawMessage(`{"type":"Point","coordinates":[0,0]}`),
		ObservedAt: at, ExpiresAt: at.Add(time.Hour),
	}
}

func TestSchedulerCollectsEveryDueLayerOnce(t *testing.T) {
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	sigmet := scripted("sigmet.intl", time.Minute)
	sigmet.observed = func(int) []Observation { return []Observation{point("sigmet.intl", "a", "fp-a", now)} }
	quake := scripted("quake.usgs", time.Minute)
	quake.observed = func(int) []Observation { return []Observation{point("quake.usgs", "q", "fp-q", now)} }

	store := NewMemoryStore()
	scheduler := NewScheduler(NewRegistry(sigmet, quake), store)
	scheduler.now = func() time.Time { return now }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	if got := sigmet.calls.Load(); got != 1 {
		t.Errorf("sigmet collected %d times, want 1", got)
	}
	if got := quake.calls.Load(); got != 1 {
		t.Errorf("quake collected %d times, want 1", got)
	}

	stored, err := store.ListLayer(context.Background(), "sigmet.intl", LayerQuery{Now: now})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(stored) != 1 {
		t.Errorf("stored %d observations, want 1", len(stored))
	}
}

func TestSchedulerSkipsLayersThatAreNotDueYet(t *testing.T) {
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	slow := scripted("eonet", time.Hour)

	scheduler := NewScheduler(NewRegistry(slow), NewMemoryStore())
	scheduler.now = func() time.Time { return now }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}

	// An hourly feed polled on a fifteen-second tick would otherwise be hit
	// 240 times an hour, which is how a free provider starts refusing us.
	if got := slow.calls.Load(); got != 1 {
		t.Errorf("collected %d times, want 1", got)
	}

	scheduler.now = func() time.Time { return now.Add(time.Hour + time.Second) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("third RunOnce: %v", err)
	}
	if got := slow.calls.Load(); got != 2 {
		t.Errorf("collected %d times after the interval elapsed, want 2", got)
	}
}

func TestSchedulerBacksOffAFailingLayerWithoutBlockingOthers(t *testing.T) {
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	broken := scripted("gdacs", time.Minute)
	broken.err = errors.New("upstream exploded")
	healthy := scripted("sigmet.intl", time.Minute)

	scheduler := NewScheduler(NewRegistry(broken, healthy), NewMemoryStore())
	scheduler.now = func() time.Time { return now }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// One dead provider must not stall the loop for everyone else.
	if got := healthy.calls.Load(); got != 1 {
		t.Errorf("healthy layer collected %d times, want 1", got)
	}

	// After one failure the broken layer waits two intervals, not one.
	scheduler.now = func() time.Time { return now.Add(time.Minute + time.Second) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if got := broken.calls.Load(); got != 1 {
		t.Errorf("broken layer collected %d times, want 1 while backing off", got)
	}

	scheduler.now = func() time.Time { return now.Add(3 * time.Minute) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("third RunOnce: %v", err)
	}
	if got := broken.calls.Load(); got != 2 {
		t.Errorf("broken layer collected %d times after backoff elapsed, want 2", got)
	}
}

func TestSchedulerLeavesUnconfiguredLayersAlone(t *testing.T) {
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	unconfigured := scripted("notam.faa", time.Minute)
	unconfigured.descriptor.Available = false
	unconfigured.err = ErrUnavailable

	scheduler := NewScheduler(NewRegistry(unconfigured), NewMemoryStore())
	scheduler.now = func() time.Time { return now }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	// A missing credential is a deployment choice, not an outage. Polling it
	// forever would log an error every tick for something nobody intends to fix.
	if got := unconfigured.calls.Load(); got != 0 {
		t.Errorf("collected %d times, want 0", got)
	}
}

func TestSchedulerHonoursDisabledLayers(t *testing.T) {
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	noisy := scripted("gdelt", time.Minute)

	scheduler := NewScheduler(NewRegistry(noisy), NewMemoryStore())
	scheduler.now = func() time.Time { return now }
	scheduler.Disabled = []string{"gdelt"}

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// The operator escape hatch: turn one misbehaving feed off without a deploy.
	if got := noisy.calls.Load(); got != 0 {
		t.Errorf("collected %d times, want 0", got)
	}
}

func TestSchedulerAppliesReplaceModeForFeedsThatPublishTheWholeWorld(t *testing.T) {
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	sigmet := scripted("sigmet.intl", time.Minute)
	sigmet.descriptor.Replace = true
	sigmet.observed = func(call int) []Observation {
		if call == 1 {
			return []Observation{
				point("sigmet.intl", "a", "fp-a", now),
				point("sigmet.intl", "b", "fp-b", now),
			}
		}
		return []Observation{point("sigmet.intl", "a", "fp-a", now)}
	}

	store := NewMemoryStore()
	scheduler := NewScheduler(NewRegistry(sigmet), store)
	scheduler.now = func() time.Time { return now }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}
	scheduler.now = func() time.Time { return now.Add(2 * time.Minute) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}

	// A cancelled SIGMET must leave the map, not linger until it expires.
	remaining, err := store.ListLayer(context.Background(), "sigmet.intl", LayerQuery{Now: now})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	if len(remaining) != 1 || remaining[0].SourceID != "a" {
		t.Errorf("remaining = %+v, want only a", remaining)
	}
}

func TestSchedulerRunStopsWithItsContext(t *testing.T) {
	sigmet := scripted("sigmet.intl", time.Hour)

	scheduler := NewScheduler(NewRegistry(sigmet), NewMemoryStore())
	scheduler.Tick = time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		scheduler.Run(ctx)
	}()

	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

// stateCapturingCollector records the State it was handed, so a test can prove
// the scheduler is feeding persisted validators back into the collector.
type stateCapturingCollector struct {
	descriptor Descriptor
	seen       []State
	next       State
	err        error
	mu         sync.Mutex
}

func (s *stateCapturingCollector) Descriptor() Descriptor { return s.descriptor }

func (s *stateCapturingCollector) Collect(_ context.Context, prev State) (Batch, error) {
	s.mu.Lock()
	s.seen = append(s.seen, prev)
	s.mu.Unlock()

	if s.err != nil {
		return Batch{}, s.err
	}
	return Batch{LayerID: s.descriptor.LayerID, State: s.next}, nil
}

func (s *stateCapturingCollector) states() []State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]State(nil), s.seen...)
}

func capturing(layerID string, interval time.Duration) *stateCapturingCollector {
	return &stateCapturingCollector{descriptor: Descriptor{
		LayerID: layerID, Label: layerID,
		Category: CategoryHazard, Kind: KindMap, Geometry: GeometryPoint,
		Provider: "test", Interval: interval, MinPlan: domain.PlanFree,
		Available: true, Attribution: "Test Provider", Licence: "public-domain",
	}}
}

func TestSchedulerPersistsValidatorsAndFeedsThemBack(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := capturing("sigmet.intl", time.Minute)
	collector.next = State{ETag: `W/"v1"`, ContentHash: "hash-1"}

	store := NewMemoryStore()
	scheduler := NewScheduler(NewRegistry(collector), store)
	scheduler.now = func() time.Time { return now }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}

	stored, err := store.LoadHealth(context.Background(), "sigmet.intl")
	if err != nil {
		t.Fatalf("LoadHealth: %v", err)
	}
	if stored.State.ETag != `W/"v1"` {
		t.Errorf("stored ETag = %q", stored.State.ETag)
	}

	scheduler.now = func() time.Time { return now.Add(2 * time.Minute) }
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}

	// Without this the validators are written and never read, and every poll
	// stays a full download.
	states := collector.states()
	if len(states) != 2 {
		t.Fatalf("collected %d times, want 2", len(states))
	}
	if states[0].ETag != "" {
		t.Errorf("first poll was handed ETag %q, want empty", states[0].ETag)
	}
	if states[1].ETag != `W/"v1"` {
		t.Errorf("second poll was handed ETag %q, want the stored one", states[1].ETag)
	}
}

func TestSchedulerTreatsNotModifiedAsAHealthyPoll(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := capturing("sigmet.intl", time.Minute)
	collector.err = ErrNotModified

	store := NewMemoryStore()
	scheduler := NewScheduler(NewRegistry(collector), store)
	scheduler.now = func() time.Time { return now }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	stored, err := store.LoadHealth(context.Background(), "sigmet.intl")
	if err != nil {
		t.Fatalf("LoadHealth: %v", err)
	}
	// An unchanged upstream is the feed working perfectly. Counting it as a
	// failure would back off the quietest, healthiest layers hardest.
	if stored.ConsecutiveFailures != 0 {
		t.Errorf("ConsecutiveFailures = %d, want 0", stored.ConsecutiveFailures)
	}
	if stored.LastError != "" {
		t.Errorf("LastError = %q, want empty", stored.LastError)
	}
	if !stored.LastSuccessAt.Equal(now) {
		t.Errorf("LastSuccessAt = %s, want %s", stored.LastSuccessAt, now)
	}
}

func TestSchedulerRecordsFailureDetailForOperators(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	collector := capturing("gdacs", time.Minute)
	collector.err = errors.New("unexpected status 502")

	store := NewMemoryStore()
	scheduler := NewScheduler(NewRegistry(collector), store)
	scheduler.now = func() time.Time { return now }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	stored, err := store.LoadHealth(context.Background(), "gdacs")
	if err != nil {
		t.Fatalf("LoadHealth: %v", err)
	}
	// The catalogue surfaces this, so a layer that has quietly been failing for
	// a day is visible rather than merely empty.
	if stored.ConsecutiveFailures != 1 {
		t.Errorf("ConsecutiveFailures = %d, want 1", stored.ConsecutiveFailures)
	}
	if stored.LastError == "" {
		t.Error("LastError is empty")
	}
}

func TestSchedulerBackoffSurvivesARestart(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()

	broken := capturing("gdacs", time.Minute)
	broken.err = errors.New("still broken")

	first := NewScheduler(NewRegistry(broken), store)
	first.now = func() time.Time { return now }
	if err := first.RunOnce(context.Background()); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}

	// A rolling deploy hands ingestion to a fresh process. Backoff held only in
	// memory would reset to full speed on every rollout, which is how a
	// struggling provider gets hammered hardest exactly when it is failing.
	restarted := NewScheduler(NewRegistry(broken), store)
	restarted.now = func() time.Time { return now.Add(time.Minute + time.Second) }
	if err := restarted.RunOnce(context.Background()); err != nil {
		t.Fatalf("restarted RunOnce: %v", err)
	}

	if got := len(broken.states()); got != 1 {
		t.Errorf("collected %d times across the restart, want 1 while backing off", got)
	}
}

func TestSchedulerReapsExpiredObservations(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore()

	stale := point("sigmet.intl", "old", "fp-old", now.Add(-4*time.Hour))
	stale.ExpiresAt = now.Add(-time.Hour)
	live := point("sigmet.intl", "new", "fp-new", now)
	if _, err := store.Apply(context.Background(), Batch{
		LayerID: "sigmet.intl", Observations: []Observation{stale, live}, ObservedAt: now,
	}, false); err != nil {
		t.Fatalf("seed: %v", err)
	}

	scheduler := NewScheduler(NewRegistry(capturing("sigmet.intl", time.Minute)), store)
	scheduler.now = func() time.Time { return now }

	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	// Nothing else deletes rows whose validity has simply lapsed, so without
	// this the table grows without bound.
	remaining, err := store.ListLayer(context.Background(), "sigmet.intl", LayerQuery{Now: now.Add(-2 * time.Hour)})
	if err != nil {
		t.Fatalf("ListLayer: %v", err)
	}
	for _, observation := range remaining {
		if observation.SourceID == "old" {
			t.Fatal("the expired observation was not reaped")
		}
	}
}

// lanedCollector records when each of its calls started, so a test can prove
// requests were spaced rather than overlapped.
type lanedCollector struct {
	descriptor Descriptor
	lane       string
	minGap     time.Duration

	mu     sync.Mutex
	starts []time.Time
	clock  func() time.Time
}

func (l *lanedCollector) Descriptor() Descriptor     { return l.descriptor }
func (l *lanedCollector) Lane() string               { return l.lane }
func (l *lanedCollector) MinInterval() time.Duration { return l.minGap }

func (l *lanedCollector) Collect(context.Context, State) (Batch, error) {
	l.mu.Lock()
	l.starts = append(l.starts, l.clock())
	l.mu.Unlock()
	return Batch{LayerID: l.descriptor.LayerID}, nil
}

func (l *lanedCollector) callTimes() []time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]time.Time(nil), l.starts...)
}

func laned(layerID, lane string, gap time.Duration, clock func() time.Time) *lanedCollector {
	return &lanedCollector{
		descriptor: Descriptor{
			LayerID: layerID, Label: layerID,
			Category: CategoryNews, Kind: KindNews, Geometry: GeometryNone,
			Provider: "test", Interval: time.Minute, MinPlan: domain.PlanFree,
			Available: true, Attribution: "Test Provider", Licence: "public-domain",
		},
		lane:   lane,
		minGap: gap,
		clock:  clock,
	}
}

func TestSchedulerSerialisesCollectorsSharingALane(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	// Two collectors in one lane. GDELT's rate limit is per service, not per
	// query, so anything sharing its lane must queue behind it rather than
	// running alongside.
	first := laned("news.a", "gdelt", 40*time.Millisecond, clock)
	second := laned("news.b", "gdelt", 40*time.Millisecond, clock)

	scheduler := NewScheduler(NewRegistry(first, second), NewMemoryStore())
	scheduler.now = clock
	scheduler.MaxConcurrent = 4

	start := time.Now()
	if err := scheduler.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	elapsed := time.Since(start)

	if len(first.callTimes()) != 1 || len(second.callTimes()) != 1 {
		t.Fatalf("calls = %d and %d, want 1 each", len(first.callTimes()), len(second.callTimes()))
	}
	// Run in parallel the pair would finish immediately; serialised behind a
	// 40ms gap the cycle cannot.
	if elapsed < 40*time.Millisecond {
		t.Errorf("cycle took %s, too fast for a serialised lane", elapsed)
	}
}

func TestSchedulerDoesNotSerialiseAcrossDifferentLanes(t *testing.T) {
	now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// A slow lane must not hold up an unrelated feed: the whole point of the
	// worker pool is that one throttled provider does not set the pace.
	slow := laned("news.gdelt", "gdelt", 400*time.Millisecond, clock)
	other := scripted("sigmet.intl", time.Minute)

	scheduler := NewScheduler(NewRegistry(slow, other), NewMemoryStore())
	scheduler.now = clock

	done := make(chan struct{})
	go func() {
		_ = scheduler.RunOnce(context.Background())
		close(done)
	}()

	deadline := time.After(2 * time.Second)
	for {
		if other.calls.Load() == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the unlaned collector never ran")
		case <-time.After(5 * time.Millisecond):
		}
	}
	<-done
}
