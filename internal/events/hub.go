package events

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// Hub fans out StreamEvents to authenticated SSE subscribers by account ID.
type Hub struct {
	mu          sync.RWMutex
	subscribers map[string]map[chan []byte]struct{}
}

func NewHub() *Hub {
	return &Hub{subscribers: make(map[string]map[chan []byte]struct{})}
}

// Subscribe registers a buffered channel for the account. The caller must
// Unsubscribe when the stream ends.
func (h *Hub) Subscribe(accountID string) chan []byte {
	ch := make(chan []byte, 16)
	h.mu.Lock()
	if h.subscribers[accountID] == nil {
		h.subscribers[accountID] = make(map[chan []byte]struct{})
	}
	h.subscribers[accountID][ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *Hub) Unsubscribe(accountID string, ch chan []byte) {
	h.mu.Lock()
	if subs := h.subscribers[accountID]; subs != nil {
		delete(subs, ch)
		if len(subs) == 0 {
			delete(h.subscribers, accountID)
		}
	}
	h.mu.Unlock()
	close(ch)
}

// Broadcast fans an event out to every subscriber, regardless of account.
//
// Situation data describes the world, not an account. The alternative to this
// method is publishing N copies of each event, one per connected account, or a
// magic account ID that every subscriber has to know to ask for. Both are
// worse than one extra method.
//
// Shares Publish's non-blocking send: a client that has stopped reading is
// dropped rather than allowed to stall ingestion, because the scheduler calls
// this on its polling path.
func (h *Hub) Broadcast(event domain.StreamEvent) {
	frame, ok := h.frame(event)
	if !ok {
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, subscribers := range h.subscribers {
		for ch := range subscribers {
			select {
			case ch <- frame:
			default:
				// Drop if the client is too slow; keep the stream healthy.
			}
		}
	}
}

// frame renders one event as an SSE frame. Marshalled once and shared across
// every recipient rather than per subscriber.
func (h *Hub) frame(event domain.StreamEvent) ([]byte, bool) {
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return nil, false
	}

	frame := append([]byte("event: "+event.Type+"\ndata: "), payload...)
	return append(frame, '\n', '\n'), true
}

func (h *Hub) Publish(event domain.StreamEvent) {
	frame, ok := h.frame(event)
	if !ok {
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subscribers[event.AccountID] {
		select {
		case ch <- frame:
		default:
			// Drop if the client is too slow; keep the stream healthy.
		}
	}
}
