package situation

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrInvalidCursor means a paging cursor could not be read.
//
// Cursors travel in URLs, so they get truncated, retyped and shared. Silently
// restarting from the top would look like the feed had reset.
var ErrInvalidCursor = errors.New("invalid news cursor")

// NewsQuery selects a page of the news rail.
type NewsQuery struct {
	Categories []string
	Countries  []string
	Languages  []string

	// Cursor continues a previous page. Empty starts from the newest item.
	Cursor string

	Limit int

	// Now is the clock used to exclude expired items, injected so tests are
	// not time-dependent.
	Now time.Time
}

// NewsPage is one page of the rail.
type NewsPage struct {
	Items []Observation

	// NextCursor is empty at the end of the feed.
	NextCursor string
}

// newsCursor is a keyset position: the sort key of the last row returned.
//
// Keyset rather than an offset because the rail is prepended to constantly. An
// OFFSET page would shift under the reader between requests, showing an item
// twice or skipping it entirely.
type newsCursor struct {
	ObservedAt time.Time
	SourceID   string
}

func encodeCursor(cursor newsCursor) string {
	raw := cursor.ObservedAt.UTC().Format(time.RFC3339Nano) + "|" + cursor.SourceID
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(encoded string) (newsCursor, error) {
	if strings.TrimSpace(encoded) == "" {
		return newsCursor{}, nil
	}

	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return newsCursor{}, fmt.Errorf("%w: not base64", ErrInvalidCursor)
	}

	at, sourceID, found := strings.Cut(string(raw), "|")
	if !found {
		return newsCursor{}, fmt.Errorf("%w: missing separator", ErrInvalidCursor)
	}

	observedAt, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return newsCursor{}, fmt.Errorf("%w: unreadable timestamp", ErrInvalidCursor)
	}
	return newsCursor{ObservedAt: observedAt.UTC(), SourceID: sourceID}, nil
}

// beforeCursor reports whether an observation sorts after the cursor position,
// under "newest first, ties broken by source ID".
//
// The tie-break is load-bearing: GDELT stamps articles to the quarter hour, so
// dozens share a timestamp exactly, and ordering by time alone would let a page
// boundary land inside a tie and skip or repeat rows.
func beforeCursor(observation Observation, cursor newsCursor) bool {
	if observation.ObservedAt.Equal(cursor.ObservedAt) {
		return observation.SourceID > cursor.SourceID
	}
	return observation.ObservedAt.Before(cursor.ObservedAt)
}

// matchesAny reports whether value is in filter, treating an empty filter as
// "no constraint" and comparing case-insensitively.
func matchesAny(filter []string, value string) bool {
	if len(filter) == 0 {
		return true
	}
	for _, candidate := range filter {
		if strings.EqualFold(strings.TrimSpace(candidate), value) {
			return true
		}
	}
	return false
}

const (
	defaultNewsLimit = 50
	maxNewsLimit     = 200
)

func newsLimit(requested int) int {
	if requested <= 0 {
		return defaultNewsLimit
	}
	if requested > maxNewsLimit {
		return maxNewsLimit
	}
	return requested
}
