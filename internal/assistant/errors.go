package assistant

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ProviderError carries the HTTP status a provider returned so a Chain can
// decide whether the next entry is worth trying. Without it every failure
// looks the same and "out of credits" is indistinguishable from "bad request".
type ProviderError struct {
	Provider string
	Model    string
	Status   int
	Body     string
}

func (e *ProviderError) Error() string {
	return fmt.Sprintf("%s/%s returned status %d: %s", e.Provider, e.Model, e.Status, e.Body)
}

// capabilityHints appear in the error body when a model rejects a request
// feature it does not implement. OpenRouter surfaces these as 400s, which are
// otherwise treated as our own bug.
var capabilityHints = []string{
	"response_format",
	"json_schema",
	"json_object",
	"structured output",
	"structured_outputs",
	"does not support",
	"unsupported parameter",
}

// IsCapability reports whether err is a provider rejecting a feature of the
// request rather than the request being malformed.
func IsCapability(err error) bool {
	var perr *ProviderError
	if !errors.As(err, &perr) {
		return false
	}
	if perr.Status != 400 && perr.Status != 422 && perr.Status != 501 {
		return false
	}
	body := strings.ToLower(perr.Body)
	for _, hint := range capabilityHints {
		if strings.Contains(body, hint) {
			return true
		}
	}
	return false
}

// Failover reports whether a Chain should try its next entry after err.
//
// The caller's context wins: if the client hung up or the request deadline
// passed, retrying elsewhere only burns providers on an answer nobody wants.
func Failover(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, ErrNoItinerary) {
		// A successful extraction that found no flights. The next model would
		// find none either, and the handler maps this to a 422.
		return false
	}
	if errors.Is(err, ErrUnavailable) {
		return true
	}

	var perr *ProviderError
	if !errors.As(err, &perr) {
		// Transport failures, timeouts against the provider, and malformed
		// responses all reach here. None of them say anything about the next
		// provider, so try it.
		return true
	}
	switch perr.Status {
	case 400, 422, 501:
		return IsCapability(err)
	case 401, 402, 403, 404, 408, 409, 413, 429:
		return true
	}
	return perr.Status >= 500
}

// Exhausted marks a Chain that ran out of entries. Handlers use it to tell
// "every provider is rate limited or broke" apart from a one-off failure.
type Exhausted struct {
	Tried    int
	Last     error
	NoCredit bool // every failure was a 402/429: retrying soon may work
}

func (e *Exhausted) Error() string {
	return fmt.Sprintf("all %d assistant providers failed: %v", e.Tried, e.Last)
}

func (e *Exhausted) Unwrap() error { return e.Last }
