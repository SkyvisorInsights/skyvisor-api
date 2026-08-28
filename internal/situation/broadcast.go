package situation

import (
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// Broadcaster fans a stream event out to every connected subscriber.
//
// An interface rather than the events hub itself so the scheduler can be tested
// without a hub, and so a deployment with no SSE wired still polls normally.
type Broadcaster interface {
	Broadcast(event domain.StreamEvent)
}

// Stream event names.
const (
	// EventLayerUpdated says one map layer's contents moved. The client
	// refreshes that layer alone.
	EventLayerUpdated = "situation.layer.updated"

	// EventAlert says something worth interrupting someone about has arrived.
	EventAlert = "situation.alert"

	// EventNews says the news rail has new stories. Separate from
	// EventLayerUpdated so a new headline does not redraw the globe.
	EventNews = "situation.news"
)

const (
	// alertThreshold is the severity score at which an arrival is worth
	// interrupting someone about: a red GDACS alert, a magnitude 6 quake, a
	// volcanic ash SIGMET. Set below the severe band's floor so the two can be
	// tuned independently.
	alertThreshold = 70

	// layerAnnounceInterval is the floor between announcements for one layer.
	//
	// A SIGMET refresh touches a hundred rows and can land every few seconds.
	// Announcing each one turns a busy layer into a fan-out storm across every
	// connected browser, each of which then refetches the layer.
	layerAnnounceInterval = 20 * time.Second
)

// announce publishes what a completed batch changed.
//
// Silent when nothing moved: an unchanged poll is the common case, and
// announcing it would wake every connected browser every few minutes to
// refetch data it already has.
// established says whether this layer had data before the batch being
// announced. Alerts are suppressed on the first poll — see below.
func (s *Scheduler) announce(descriptor Descriptor, delta Delta, established bool) {
	if s.Broadcaster == nil || !delta.Changed() {
		return
	}

	payload := &domain.SituationDelta{
		Layer:       descriptor.LayerID,
		Added:       delta.Added,
		Updated:     delta.Updated,
		Removed:     delta.Removed,
		MaxSeverity: severityForScore(delta.MaxSeverityScore),
		Headline:    delta.Headline,
		Score:       delta.MaxSeverityScore,
	}

	// The rail and the map refresh independently, so they get their own event.
	// One type for both would have every new story redraw the globe.
	eventType := EventLayerUpdated
	if descriptor.Kind == KindNews {
		eventType = EventNews
	}

	if s.mayAnnounce(descriptor.LayerID) {
		s.Broadcaster.Broadcast(domain.StreamEvent{Type: eventType, Situation: payload})
	}

	// Alerts are deliberately not throttled with the layer, and fire only on
	// arrivals into a layer that already had data.
	//
	// Something newly severe is the one case worth interrupting someone about,
	// and suppressing it to save a frame would be the wrong trade. But on a
	// cold start every observation is an arrival, including disasters that have
	// been running for a week — alerting on those says "we just booted" rather
	// than "something happened", and turns every deploy into a burst of alerts
	// about a world that had not changed.
	if established && delta.AddedMaxScore >= alertThreshold {
		s.Broadcaster.Broadcast(domain.StreamEvent{
			Type: EventAlert,
			Situation: &domain.SituationDelta{
				Layer:       descriptor.LayerID,
				Added:       delta.Added,
				MaxSeverity: severityForScore(delta.AddedMaxScore),
				Headline:    delta.AddedHeadline,
				Score:       delta.AddedMaxScore,
			},
		})
	}
}

// mayAnnounce reports whether this layer is outside its announcement throttle,
// recording the announcement when it is.
func (s *Scheduler) mayAnnounce(layerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if last, ok := s.announced[layerID]; ok && now.Sub(last) < layerAnnounceInterval {
		return false
	}
	s.announced[layerID] = now
	return true
}

// severityForScore maps a score onto the shared severity vocabulary. Kept here
// rather than in the feeds package so the wire format does not depend on which
// collector produced the number.
func severityForScore(score int) string {
	switch {
	case score >= 80:
		return string(SeveritySevere)
	case score >= 60:
		return string(SeverityWarning)
	case score >= 40:
		return string(SeverityWatch)
	case score >= 20:
		return string(SeverityAdvisory)
	default:
		return string(SeverityInfo)
	}
}
