package accounts

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
)

var (
	ErrInvalidIdentity = errors.New("identity issuer and subject are required")
	ErrNotFound        = errors.New("account not found")
)

// Identity is one external OIDC identity (issuer + subject pair). Several
// identities may map to the same internal account.
type Identity struct {
	Issuer  string
	Subject string
}

// Account is the internal, provider-independent owner of trips, billing, and
// entitlements. Its ID is the only identifier other tables may reference.
type Account struct {
	ID                   string      `json:"id"`
	CreatedAt            time.Time   `json:"created_at"`
	Plan                 domain.Plan `json:"plan"`
	WatchLimit           int         `json:"watch_limit"`
	ProTrialUsed         bool        `json:"pro_trial_used"`
	Email                string      `json:"email,omitempty"`
	EmailAlerts          bool        `json:"email_alerts"`
	StripeCustomerID     string      `json:"stripe_customer_id,omitempty"`
	StripeSubscriptionID string      `json:"stripe_subscription_id,omitempty"`
}

func (a Account) Entitlements(activeWatches int) domain.Entitlements {
	limit := a.WatchLimit
	if domain.IsPaidPlan(a.Plan) {
		limit = -1
	} else if limit <= 0 {
		limit = domain.FreeWatchLimit
	}
	canCreate := limit < 0 || activeWatches < limit
	windowDays := domain.FreeAnalyticsWindowDays
	canExport := false
	if domain.IsPaidPlan(a.Plan) {
		windowDays = domain.ProAnalyticsWindowDays
		canExport = true
	}
	canLogistics := a.Plan == domain.PlanBusiness
	canTeam := a.Plan == domain.PlanBusiness
	seatLimit := 0
	if canTeam {
		seatLimit = domain.BusinessTeamSeatLimit
	}
	mcpRead, mcpAction, assistant := usageLimitsForPlan(a.Plan)
	situationTier, situationHistory := situationLimitsForPlan(a.Plan)
	return domain.Entitlements{
		Plan:                a.Plan,
		WatchLimit:          limit,
		ActiveWatches:       activeWatches,
		CanCreateWatch:      canCreate,
		ProTrialEligible:    !a.ProTrialUsed && a.Plan == domain.PlanFree,
		EmailAlerts:         a.EmailAlerts,
		AnalyticsWindowDays: windowDays,
		CanExportAnalytics:  canExport,
		CanAccessLogistics:  canLogistics,
		CanTeamShare:        canTeam,
		TeamSeatLimit:       seatLimit,
		MCPDailyReadLimit:   mcpRead,
		MCPDailyActionLimit: mcpAction,
		AssistantDailyLimit: assistant,

		SituationLayerTier:    situationTier,
		SituationHistoryHours: situationHistory,
		// Export writes somebody else's licensed data to a file the customer
		// then controls, so it is gated more narrowly than reading it.
		CanExportSituation: a.Plan == domain.PlanBusiness,
	}
}

// situationLimitsForPlan maps a plan onto the situation layer tier it unlocks
// and how far back it may read.
func situationLimitsForPlan(plan domain.Plan) (tier string, historyHours int) {
	switch plan {
	case domain.PlanBusiness:
		return domain.SituationTierBusiness, domain.BusinessSituationHistoryHours
	case domain.PlanPro:
		return domain.SituationTierPro, domain.ProSituationHistoryHours
	default:
		return domain.SituationTierCore, domain.FreeSituationHistoryHours
	}
}

func usageLimitsForPlan(plan domain.Plan) (mcpRead, mcpAction, assistant int) {
	switch plan {
	case domain.PlanBusiness:
		return domain.BusinessMCPDailyReadLimit, domain.BusinessMCPDailyActionLimit, domain.BusinessAssistantDailyLimit
	case domain.PlanPro:
		return domain.ProMCPDailyReadLimit, domain.ProMCPDailyActionLimit, domain.ProAssistantDailyLimit
	default:
		return domain.FreeMCPDailyReadLimit, domain.FreeMCPDailyActionLimit, domain.FreeAssistantDailyLimit
	}
}

type Store interface {
	// Resolve returns the account linked to the identity, creating both on
	// first sight. It is safe to call concurrently for the same identity.
	Resolve(context.Context, Identity) (Account, error)
	Get(context.Context, string) (Account, error)
	GetByStripeCustomer(context.Context, string) (Account, error)
	SetPlan(context.Context, string, domain.Plan, string, string) (Account, error)
	MarkProTrialUsed(context.Context, string) error
	SetStripeCustomer(context.Context, string, string) error
	SyncEmail(context.Context, string, string) (Account, error)
	SetEmailAlerts(context.Context, string, bool) (Account, error)
}

func (i Identity) validate() error {
	if strings.TrimSpace(i.Issuer) == "" || strings.TrimSpace(i.Subject) == "" {
		return ErrInvalidIdentity
	}
	return nil
}

func newAccount(now time.Time) Account {
	return Account{
		ID:          uuid.NewString(),
		CreatedAt:   now.UTC(),
		Plan:        domain.PlanFree,
		WatchLimit:  domain.FreeWatchLimit,
		EmailAlerts: true,
	}
}

type MemoryStore struct {
	mu      sync.Mutex
	byID    map[string]Account
	byIdent map[Identity]string
	now     func() time.Time
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		byID:    make(map[string]Account),
		byIdent: make(map[Identity]string),
		now:     time.Now,
	}
}

func (s *MemoryStore) Resolve(_ context.Context, identity Identity) (Account, error) {
	if err := identity.validate(); err != nil {
		return Account{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.byIdent[identity]; ok {
		return s.byID[id], nil
	}
	account := newAccount(s.now())
	s.byID[account.ID] = account
	s.byIdent[identity] = account.ID
	return account, nil
}

func (s *MemoryStore) Get(_ context.Context, id string) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account, ok := s.byID[id]
	if !ok {
		return Account{}, ErrNotFound
	}
	return account, nil
}

func (s *MemoryStore) GetByStripeCustomer(_ context.Context, customerID string) (Account, error) {
	customerID = strings.TrimSpace(customerID)
	if customerID == "" {
		return Account{}, ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, account := range s.byID {
		if account.StripeCustomerID == customerID {
			return account, nil
		}
	}
	return Account{}, ErrNotFound
}

func (s *MemoryStore) SetPlan(_ context.Context, id string, plan domain.Plan, customerID, subscriptionID string) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account, ok := s.byID[id]
	if !ok {
		return Account{}, ErrNotFound
	}
	account.Plan = plan
	if domain.IsPaidPlan(plan) {
		account.WatchLimit = -1
	} else {
		account.WatchLimit = domain.FreeWatchLimit
	}
	if customerID != "" {
		account.StripeCustomerID = customerID
	}
	if subscriptionID != "" {
		account.StripeSubscriptionID = subscriptionID
	}
	if plan == domain.PlanFree {
		account.StripeSubscriptionID = ""
	}
	s.byID[id] = account
	return account, nil
}

func (s *MemoryStore) MarkProTrialUsed(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	account, ok := s.byID[id]
	if !ok {
		return ErrNotFound
	}
	account.ProTrialUsed = true
	s.byID[id] = account
	return nil
}

func (s *MemoryStore) SetStripeCustomer(_ context.Context, id, customerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	account, ok := s.byID[id]
	if !ok {
		return ErrNotFound
	}
	account.StripeCustomerID = customerID
	s.byID[id] = account
	return nil
}

func (s *MemoryStore) SyncEmail(_ context.Context, id, email string) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account, ok := s.byID[id]
	if !ok {
		return Account{}, ErrNotFound
	}
	email = strings.TrimSpace(strings.ToLower(email))
	if email != "" {
		account.Email = email
		s.byID[id] = account
	}
	return account, nil
}

func (s *MemoryStore) SetEmailAlerts(_ context.Context, id string, enabled bool) (Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	account, ok := s.byID[id]
	if !ok {
		return Account{}, ErrNotFound
	}
	account.EmailAlerts = enabled
	s.byID[id] = account
	return account, nil
}

type accountContextKey struct{}

func WithAccount(ctx context.Context, account Account) context.Context {
	return context.WithValue(ctx, accountContextKey{}, account)
}

func FromContext(ctx context.Context) (Account, bool) {
	account, ok := ctx.Value(accountContextKey{}).(Account)
	return account, ok && account.ID != ""
}

var _ Store = (*MemoryStore)(nil)
