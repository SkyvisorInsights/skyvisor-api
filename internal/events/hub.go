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

func (h *Hub) Publish(event domain.StreamEvent) {
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return
	}
	frame := append([]byte("event: "+event.Type+"\ndata: "), payload...)
	frame = append(frame, '\n', '\n')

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
