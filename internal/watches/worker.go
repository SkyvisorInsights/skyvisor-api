package watches

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/accounts"
	"github.com/SkyvisorInsights/skyvisor-api/internal/agentinbox"
	"github.com/SkyvisorInsights/skyvisor-api/internal/aviation"
	"github.com/SkyvisorInsights/skyvisor-api/internal/devices"
	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/SkyvisorInsights/skyvisor-api/internal/events"
	"github.com/SkyvisorInsights/skyvisor-api/internal/notify"
	"github.com/SkyvisorInsights/skyvisor-api/internal/push"
)

// defaultMaxConcurrent bounds simultaneous watch refreshes. Each refresh makes
// an upstream lookup with a 12s timeout, so a serial loop over enough watches
// overruns the tick and delays every alert queued behind it.
const defaultMaxConcurrent = 8

// Worker polls active watches and publishes change events to the SSE hub,
// email mailer, and mobile push channels.
type Worker struct {
	Store    Store
	Accounts accounts.Store
	Devices  devices.Store
	Flights  aviation.Source
	Hub      *events.Hub
	Mailer   notify.Mailer
	Push     push.Pusher
	Inbox    agentinbox.Store
	Interval time.Duration

	// MaxConcurrent bounds simultaneous refreshes. The upstream source applies
	// its own rate gate, so this ceiling exists to keep database and alert
	// dispatch latency off the critical path, not to increase upstream load.
	MaxConcurrent int

	// lastInboxPrune throttles retention sweeps. Only Run touches it, so the
	// single-goroutine access needs no lock.
	lastInboxPrune time.Time
}

func (w *Worker) Run(ctx context.Context) {
	if w.Interval <= 0 {
		w.Interval = 45 * time.Second
	}
	ticker := time.NewTicker(w.Interval)
	defer ticker.Stop()

	w.poll(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.poll(ctx)
			w.pruneInbox(ctx)
		}
	}
}

// inboxPruneInterval is how often retention is swept. The watch ticker runs
// every 45 seconds by default, which is far too often for a delete across the
// whole table, so this rides that ticker on a slower schedule of its own.
const inboxPruneInterval = time.Hour

// pruneInbox sweeps inbox retention, at most once per inboxPruneInterval.
func (w *Worker) pruneInbox(ctx context.Context) {
	if w.Inbox == nil {
		return
	}
	now := time.Now().UTC()
	if !w.lastInboxPrune.IsZero() && now.Sub(w.lastInboxPrune) < inboxPruneInterval {
		return
	}
	w.lastInboxPrune = now
	removed, err := w.Inbox.Prune(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "prune agent inbox", "error", err)
		return
	}
	if removed > 0 {
		slog.InfoContext(ctx, "pruned agent inbox events", "removed", removed)
	}
}

func (w *Worker) poll(ctx context.Context) {
	if w.Store == nil || w.Flights == nil {
		return
	}
	items, err := w.Store.ListActive(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "list active watches", "error", err)
		return
	}
	limit := w.MaxConcurrent
	if limit <= 0 {
		limit = defaultMaxConcurrent
	}

	slots := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			break
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Go(func() {
			defer func() { <-slots }()
			w.refresh(ctx, item)
		})
	}
	wg.Wait()
}

func (w *Worker) refresh(ctx context.Context, item ActiveWatch) {
	lookupCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	flight, err := w.Flights.Flight(lookupCtx, item.FlightNumber)
	if err != nil {
		slog.DebugContext(ctx, "watch flight lookup", "flight", item.FlightNumber, "error", err)
		return
	}
	now := time.Now().UTC()
	flight.UpdatedAt = now
	if SnapshotEqual(item.Snapshot, &flight) {
		_ = w.Store.UpdateSnapshot(ctx, item.ID, &flight, "", now)
		return
	}
	eventType := DiffEventType(item.Snapshot, &flight)
	if err := w.Store.UpdateSnapshot(ctx, item.ID, &flight, eventType, now); err != nil {
		slog.ErrorContext(ctx, "update watch snapshot", "error", err, "watch_id", item.ID)
		return
	}
	copyFlight := flight
	event := domain.StreamEvent{
		Type:      eventType,
		AccountID: item.AccountID,
		WatchID:   item.ID,
		Flight:    &copyFlight,
		Message:   EventMessage(eventType, flight),
		At:        now,
	}
	if w.Hub != nil {
		w.Hub.Publish(event)
	}
	w.emailAlert(ctx, event)
	w.pushAlert(ctx, event)
	w.inboxAlert(ctx, event)
}

// inboxAlert enqueues the event for agents to drain.
//
// This is a fourth delivery channel beside the hub, email and push, and it
// exists because the hub is the only one an agent could use and the hub drops
// events for consumers that are not connected. An agent is disconnected
// between turns, so without a durable queue it would see almost nothing.
//
// A failure here is logged and swallowed, like the other channels: one alert
// route being down must not suppress the rest.
func (w *Worker) inboxAlert(ctx context.Context, event domain.StreamEvent) {
	if w.Inbox == nil {
		return
	}
	if err := w.Inbox.Append(ctx, agentinbox.AppendInput{
		AccountID: event.AccountID,
		WatchID:   event.WatchID,
		EventType: event.Type,
		Message:   event.Message,
		Flight:    event.Flight,
		At:        event.At,
	}); err != nil {
		slog.ErrorContext(ctx, "append agent inbox event", "error", err, "account_id", event.AccountID)
	}
}

func (w *Worker) emailAlert(ctx context.Context, event domain.StreamEvent) {
	if w.Mailer == nil || w.Accounts == nil {
		return
	}
	account, err := w.Accounts.Get(ctx, event.AccountID)
	if err != nil {
		slog.DebugContext(ctx, "load account for alert", "error", err)
		return
	}
	if !account.EmailAlerts || account.Email == "" {
		return
	}
	alert := notify.FormatWatchAlert(event)
	alert.To = account.Email
	mailCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := w.Mailer.SendAlert(mailCtx, alert); err != nil {
		slog.ErrorContext(ctx, "send flight alert email", "error", err, "account_id", account.ID)
	}
}

func (w *Worker) pushAlert(ctx context.Context, event domain.StreamEvent) {
	if w.Push == nil || w.Devices == nil {
		return
	}
	deviceList, err := w.Devices.ListByAccount(ctx, event.AccountID)
	if err != nil {
		slog.DebugContext(ctx, "list devices for push", "error", err)
		return
	}
	title, body, data := push.FormatPushAlert(event)
	for _, device := range deviceList {
		pushCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		err := w.Push.SendAlert(pushCtx, device, title, body, data)
		cancel()
		if err != nil {
			slog.ErrorContext(ctx, "send push alert", "error", err, "platform", device.Platform, "account_id", event.AccountID)
		}
	}
}
