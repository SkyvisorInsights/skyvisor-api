package assistant

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// DefaultCooldown is how long a provider is skipped after it reports no
// credit or a rate limit. Short enough that a topped-up account recovers on
// its own, long enough that a dead provider costs one slow request, not all
// of them.
const DefaultCooldown = 5 * time.Minute

// ChainEntry is one provider+model candidate. Service and Importer are the
// same concrete client; both are held so a Chain can satisfy either interface.
type ChainEntry struct {
	Provider string
	Model    string
	// Free marks a zero-cost model. Free-plan traffic starts at the first
	// such entry so it never spends paid credit.
	Free     bool
	Service  Service
	Importer Importer
}

// Chain calls providers in order, moving to the next one when a provider is
// out of credit, rate limited, unauthorized, or broken. It implements both
// Service and Importer so nothing downstream knows a chain is involved.
type Chain struct {
	entries          []ChainEntry
	cooldown         time.Duration
	freePlanUsesFree bool
	now              func() time.Time

	mu    sync.Mutex
	until map[int]time.Time
}

func NewChain(entries []ChainEntry, cooldown time.Duration, freePlanUsesFree bool) *Chain {
	if cooldown <= 0 {
		cooldown = DefaultCooldown
	}
	return &Chain{
		entries:          entries,
		cooldown:         cooldown,
		freePlanUsesFree: freePlanUsesFree,
		now:              time.Now,
		until:            make(map[int]time.Time),
	}
}

// Len reports how many usable entries the chain holds.
func (c *Chain) Len() int { return len(c.entries) }

// Entries returns the resolved chain for startup logging. Credentials never
// appear here — only provider names and model IDs.
func (c *Chain) Entries() []ChainEntry { return c.entries }

// Model is the head of the chain. What actually answered a given request is
// on Answer.Model.
func (c *Chain) Model() string {
	if len(c.entries) == 0 {
		return ""
	}
	return c.entries[0].Model
}

func (c *Chain) Ask(ctx context.Context, question string) (Answer, error) {
	return runChain(c, ctx, "ask", func(entry ChainEntry) (Answer, error) {
		return entry.Service.Ask(ctx, question)
	})
}

func (c *Chain) AskGrounded(ctx context.Context, question, tripContext string) (Answer, error) {
	return runChain(c, ctx, "ask_grounded", func(entry ChainEntry) (Answer, error) {
		return entry.Service.AskGrounded(ctx, question, tripContext)
	})
}

func (c *Chain) ExtractItinerary(ctx context.Context, text string) (Itinerary, error) {
	return runChain(c, ctx, "extract_itinerary", func(entry ChainEntry) (Itinerary, error) {
		return entry.Importer.ExtractItinerary(ctx, text)
	})
}

// start is the first entry a caller on this plan may use. Free accounts skip
// straight to the free models; if the chain has none, they fall back to the
// head rather than getting nothing.
func (c *Chain) start(ctx context.Context) int {
	if !c.freePlanUsesFree || PlanFromContext(ctx) != domain.PlanFree {
		return 0
	}
	for i, entry := range c.entries {
		if entry.Free {
			return i
		}
	}
	return 0
}

func (c *Chain) cooling(index int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.until[index]
	return ok && c.now().Before(until)
}

// cool sidelines an entry that reported no credit or a rate limit. Other
// failures are not cooled: a one-off 500 should not remove a good provider.
func (c *Chain) cool(index int, err error) {
	var perr *ProviderError
	if !errors.As(err, &perr) {
		return
	}
	if perr.Status != 402 && perr.Status != 429 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.until[index] = c.now().Add(c.cooldown)
}

func runChain[T any](c *Chain, ctx context.Context, op string, call func(ChainEntry) (T, error)) (T, error) {
	var zero T
	if len(c.entries) == 0 {
		return zero, ErrUnavailable
	}

	start := c.start(ctx)
	var (
		last     error
		tried    int
		noCredit = true
	)

	// Two passes: the first honours cooldowns, the second ignores them so a
	// fully-cooled chain still attempts a call instead of failing outright.
	for pass := 0; pass < 2; pass++ {
		for i := start; i < len(c.entries); i++ {
			if pass == 0 && c.cooling(i) {
				continue
			}
			if pass == 1 && !c.cooling(i) {
				continue // already attempted in pass 0
			}
			entry := c.entries[i]
			result, err := call(entry)
			if err == nil {
				return result, nil
			}
			tried++
			last = err
			c.cool(i, err)
			if !isNoCredit(err) {
				noCredit = false
			}
			if !Failover(ctx, err) {
				return zero, err
			}
			slog.WarnContext(ctx, "assistant provider failed, trying next",
				"op", op,
				"provider", entry.Provider,
				"model", entry.Model,
				"status", statusOf(err),
				"error", err,
			)
		}
		if tried > 0 {
			break
		}
	}

	if last == nil {
		return zero, ErrUnavailable
	}
	return zero, &Exhausted{Tried: tried, Last: last, NoCredit: noCredit}
}

func isNoCredit(err error) bool {
	var perr *ProviderError
	if !errors.As(err, &perr) {
		return false
	}
	return perr.Status == 402 || perr.Status == 429
}

func statusOf(err error) int {
	var perr *ProviderError
	if !errors.As(err, &perr) {
		return 0
	}
	return perr.Status
}

var (
	_ Service  = (*Chain)(nil)
	_ Importer = (*Chain)(nil)
)
