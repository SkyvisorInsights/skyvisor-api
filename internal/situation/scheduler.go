package situation

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultTick          = 15 * time.Second
	defaultMaxConcurrent = 4
	maxBackoffExponent   = 6
	maxBackoff           = 30 * time.Minute
	defaultReapInterval  = 5 * time.Minute
)

// Scheduler polls every registered collector on its own cadence.
//
// A separate worker from watches.Worker rather than an extension of it: a dead
// SIGMET feed must not stall flight watches, and these cadences span sixty
// seconds to twenty-four hours where watches has exactly one.
//
// Poll state lives in the store rather than in this struct, so a restarted or
// newly-elected scheduler resumes with the validators and the backoff the last
// one had earned.
type Scheduler struct {
	registry *Registry
	store    Store

	// Tick is how often due layers are looked for, not how often any layer is
	// polled. Each layer has its own interval.
	Tick time.Duration

	// MaxConcurrent bounds simultaneous upstream requests. Without a ceiling a
	// single large download starves every other feed of a worker.
	MaxConcurrent int

	// Disabled names layers to skip, so one misbehaving feed can be turned off
	// without a deploy.
	Disabled []string

	// Places loads aerodrome reference data. Optional: nothing else depends on
	// it being wired, and a deployment without it simply cannot resolve codes.
	Places PlaceLoader

	// Broadcaster receives change announcements. Nil means no SSE is wired,
	// which is a supported configuration rather than an error.
	Broadcaster Broadcaster

	// Lease elects a single writer across replicas. Nil means this process is
	// the only writer, which is the case in single-process development and in
	// the unit tests; it does not mean "do nothing".
	Lease Lease

	// ReapInterval is how often lapsed observations are deleted. Reaping on
	// every tick would be a needless write against a table that changes slowly.
	ReapInterval time.Duration

	// Retention is the hard ceiling on observation age, independent of the
	// validity a feed claims. Zero applies no ceiling.
	Retention time.Duration

	now func() time.Time

	mu sync.Mutex
	// unavailable latches layers whose credential is missing. That is a
	// deployment choice rather than an outage, so it is not retried and not
	// persisted: the next deploy may well configure it.
	unavailable map[string]struct{}
	lastReap    time.Time

	// lanes serialise collectors that share a rate-limited provider. Held for
	// the process lifetime so the spacing survives across cycles, not just
	// within one.
	lanes map[string]*lane

	// announced is when each layer last had a change announced, for the
	// per-layer throttle.
	announced map[string]time.Time

	// standby keeps the "another replica is polling" line to once per
	// transition rather than once per tick.
	standby atomic.Bool
}

func NewScheduler(registry *Registry, store Store) *Scheduler {
	return &Scheduler{
		registry:      registry,
		store:         store,
		Tick:          defaultTick,
		MaxConcurrent: defaultMaxConcurrent,
		ReapInterval:  defaultReapInterval,
		now:           func() time.Time { return time.Now().UTC() },
		unavailable:   make(map[string]struct{}),
		lanes:         make(map[string]*lane),
		announced:     make(map[string]time.Time),
	}
}

// Run polls until the context is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	tick := s.Tick
	if tick <= 0 {
		tick = defaultTick
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()

	slog.InfoContext(ctx, "situation scheduler started",
		"layers", len(s.registry.Collectors()), "tick", tick)

	for {
		select {
		case <-ctx.Done():
			// Release explicitly rather than relying on the connection being
			// reaped: a rolling deploy otherwise leaves the next replica idle
			// until then, stalling ingestion for no reason.
			if s.Lease != nil {
				releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				s.Lease.Release(releaseCtx)
				cancel()
			}
			slog.InfoContext(ctx, "situation scheduler stopped")
			return
		case <-ticker.C:
			if err := s.RunOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				slog.ErrorContext(ctx, "situation scheduler cycle", "error", err)
			}
		}
	}
}

// RunOnce polls every layer that is currently due, concurrently, and reaps
// lapsed observations. Failures are recorded per layer rather than returned, so
// one bad provider cannot abort the cycle for the rest.
func (s *Scheduler) RunOnce(ctx context.Context) error {
	if !s.holdsLease(ctx) {
		return ctx.Err()
	}

	due := s.dueCollectors(ctx)

	if len(due) > 0 {
		limit := s.MaxConcurrent
		if limit <= 0 {
			limit = defaultMaxConcurrent
		}
		slots := make(chan struct{}, limit)

		var wg sync.WaitGroup
		for _, work := range due {
			wg.Add(1)
			go func(work dueLayer) {
				defer wg.Done()

				select {
				case slots <- struct{}{}:
					defer func() { <-slots }()
				case <-ctx.Done():
					return
				}
				s.collect(ctx, work.collector, work.health)
			}(work)
		}
		wg.Wait()
	}

	s.loadPlaces(ctx)
	s.reap(ctx)
	return ctx.Err()
}

// holdsLease reports whether this process may poll this cycle.
//
// A lease error is treated as "not mine": polling anyway is exactly the
// behaviour the lease exists to prevent, and a replica that stays quiet for a
// cycle costs nothing while the other one is working.
func (s *Scheduler) holdsLease(ctx context.Context) bool {
	if s.Lease == nil {
		return true
	}

	granted, err := s.Lease.Acquire(ctx)
	if err != nil {
		slog.WarnContext(ctx, "situation lease unavailable", "error", err)
		return false
	}
	if !granted && !s.standby.Swap(true) {
		slog.InfoContext(ctx, "situation scheduler standing by", "reason", "another replica holds the lease")
	}
	if granted {
		s.standby.Store(false)
	}
	return granted
}

type dueLayer struct {
	collector Collector
	health    SourceHealth
}

func (s *Scheduler) dueCollectors(ctx context.Context) []dueLayer {
	now := s.now()
	due := make([]dueLayer, 0, len(s.registry.Collectors()))

	for _, collector := range s.registry.Collectors() {
		descriptor := collector.Descriptor()

		if slices.Contains(s.Disabled, descriptor.LayerID) {
			continue
		}
		// A layer whose provider needs a credential nobody registered is not
		// broken, it is switched off. Polling it would log an error every tick
		// for something no one intends to fix.
		if !descriptor.Available || s.isUnavailable(descriptor.LayerID) {
			continue
		}

		health, err := s.store.LoadHealth(ctx, descriptor.LayerID)
		if err != nil {
			slog.WarnContext(ctx, "situation health unreadable", "layer", descriptor.LayerID, "error", err)
			continue
		}
		if now.Before(nextDue(health, descriptor)) {
			continue
		}
		due = append(due, dueLayer{collector: collector, health: health})
	}
	return due
}

// nextDue is derived from the persisted poll rather than stored, so a clock
// change or a schema without a due column cannot leave a layer stuck.
//
// A layer that has never been polled is due immediately.
func nextDue(health SourceHealth, descriptor Descriptor) time.Time {
	if health.LastFetchedAt.IsZero() {
		return time.Time{}
	}

	wait := descriptor.Interval
	if health.ConsecutiveFailures > 0 {
		wait = descriptor.Interval << min(health.ConsecutiveFailures, maxBackoffExponent)
		if wait > maxBackoff {
			wait = maxBackoff
		}
	}
	return health.LastFetchedAt.Add(wait)
}

// lane is a single-slot queue with a minimum gap between releases.
type lane struct {
	mu       sync.Mutex
	lastCall time.Time
}

// wait blocks until this lane may issue another request.
//
// The mutex is held for the whole wait on purpose: it is what makes the lane
// single-slot. Releasing it while sleeping would let every waiting collector
// wake at once, which is the behaviour this exists to prevent.
func (l *lane) wait(ctx context.Context, gap time.Duration, now func() time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.lastCall.IsZero() {
		if elapsed := now().Sub(l.lastCall); elapsed < gap {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(gap - elapsed):
			}
		}
	}
	l.lastCall = now()
	return nil
}

func (s *Scheduler) laneFor(name string) *lane {
	s.mu.Lock()
	defer s.mu.Unlock()

	existing, ok := s.lanes[name]
	if !ok {
		existing = &lane{}
		s.lanes[name] = existing
	}
	return existing
}

func (s *Scheduler) collect(ctx context.Context, collector Collector, health SourceHealth) {
	descriptor := collector.Descriptor()

	// Queue behind anything else using this provider before starting the
	// clock, so the timeout covers the request rather than the wait for a slot.
	if serialized, ok := collector.(Serialized); ok {
		if err := s.laneFor(serialized.Lane()).wait(ctx, serialized.MinInterval(), s.now); err != nil {
			return
		}
	}

	now := s.now()

	timeout := descriptor.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	batch, err := collector.Collect(callCtx, health.State)

	health.LayerID = descriptor.LayerID
	health.LastFetchedAt = now

	switch {
	case errors.Is(err, ErrUnavailable):
		s.markUnavailable(descriptor.LayerID)
		slog.InfoContext(ctx, "situation layer is not configured", "layer", descriptor.LayerID)
		return

	case errors.Is(err, ErrNotModified):
		// An unchanged upstream is the feed working perfectly. Counting it as a
		// failure would back off the quietest, healthiest layers hardest.
		health.LastSuccessAt = now
		health.LastError = ""
		health.ConsecutiveFailures = 0

	case err != nil:
		health.LastError = err.Error()
		health.ConsecutiveFailures++
		slog.WarnContext(ctx, "situation layer collect failed",
			"layer", descriptor.LayerID, "error", err,
			"consecutive_failures", health.ConsecutiveFailures)

	default:
		// Captured before the write: afterwards every layer looks established.
		established := !health.LastSuccessAt.IsZero()

		delta, applyErr := s.store.Apply(ctx, batch, descriptor.Replace)
		if applyErr != nil {
			health.LastError = applyErr.Error()
			health.ConsecutiveFailures++
			slog.ErrorContext(ctx, "situation layer store failed",
				"layer", descriptor.LayerID, "error", applyErr)
			break
		}

		health.State = batch.State
		health.LastSuccessAt = now
		health.LastError = ""
		health.ConsecutiveFailures = 0
		health.ObservationCount = len(batch.Observations)

		if delta.Changed() {
			slog.DebugContext(ctx, "situation layer updated", "layer", descriptor.LayerID,
				"added", delta.Added, "updated", delta.Updated, "removed", delta.Removed)
		}
		s.announce(descriptor, delta, established)
	}

	if err := s.store.SaveHealth(ctx, health); err != nil {
		slog.WarnContext(ctx, "situation health not saved", "layer", descriptor.LayerID, "error", err)
	}
}

// loadPlaces refreshes the aerodrome reference set.
//
// Runs on the same health row and conditional-GET machinery as the observation
// collectors, so it inherits the stored validators and the daily cadence
// without a second scheduling mechanism. That matters more here than anywhere
// else: the file is twelve megabytes and the host answers 304 when nothing has
// changed.
func (s *Scheduler) loadPlaces(ctx context.Context) {
	if s.Places == nil {
		return
	}

	layerID := s.Places.LayerID()
	health, err := s.store.LoadHealth(ctx, layerID)
	if err != nil {
		slog.WarnContext(ctx, "situation places health unreadable", "error", err)
		return
	}

	now := s.now()
	interval := s.Places.Interval()
	if !health.LastFetchedAt.IsZero() && now.Sub(health.LastFetchedAt) < interval {
		return
	}

	places, state, err := s.Places.Load(ctx, health.State)

	health.LayerID = layerID
	health.LastFetchedAt = now

	switch {
	case errors.Is(err, ErrNotModified):
		health.LastSuccessAt = now
		health.LastError = ""
		health.ConsecutiveFailures = 0

	case err != nil:
		// The previous set stays in place. Wiping it would break every code
		// lookup until the next successful download, a day later.
		health.LastError = err.Error()
		health.ConsecutiveFailures++
		slog.WarnContext(ctx, "situation places load failed", "error", err,
			"consecutive_failures", health.ConsecutiveFailures)

	default:
		written, writeErr := s.store.ReplacePlaces(ctx, places)
		if writeErr != nil {
			health.LastError = writeErr.Error()
			health.ConsecutiveFailures++
			slog.ErrorContext(ctx, "situation places store failed", "error", writeErr)
			break
		}
		health.State = state
		health.LastSuccessAt = now
		health.LastError = ""
		health.ConsecutiveFailures = 0
		health.ObservationCount = written
		slog.InfoContext(ctx, "situation places refreshed", "places", written)
	}

	if err := s.store.SaveHealth(ctx, health); err != nil {
		slog.WarnContext(ctx, "situation places health not saved", "error", err)
	}
}

// reap deletes observations whose validity has lapsed, at most once per
// ReapInterval. Nothing else removes them, so without this the table grows
// without bound.
func (s *Scheduler) reap(ctx context.Context) {
	now := s.now()

	interval := s.ReapInterval
	if interval <= 0 {
		interval = defaultReapInterval
	}

	s.mu.Lock()
	if !s.lastReap.IsZero() && now.Sub(s.lastReap) < interval {
		s.mu.Unlock()
		return
	}
	s.lastReap = now
	s.mu.Unlock()

	var observedBefore time.Time
	if s.Retention > 0 {
		observedBefore = now.Add(-s.Retention)
	}

	removed, err := s.store.Reap(ctx, now, observedBefore)
	if err != nil {
		slog.WarnContext(ctx, "situation reap failed", "error", err)
		return
	}
	if removed > 0 {
		slog.DebugContext(ctx, "situation observations reaped", "removed", removed)
	}
}

func (s *Scheduler) isUnavailable(layerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.unavailable[layerID]
	return ok
}

func (s *Scheduler) markUnavailable(layerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unavailable[layerID] = struct{}{}
}
