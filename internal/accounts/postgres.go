package accounts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool, now: time.Now}
}

func (s *PostgresStore) Resolve(ctx context.Context, identity Identity) (Account, error) {
	if err := identity.validate(); err != nil {
		return Account{}, err
	}
	account, err := s.lookup(ctx, identity)
	if err == nil {
		return account, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Account{}, fmt.Errorf("look up identity: %w", err)
	}

	created := newAccount(s.now())
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Account{}, fmt.Errorf("begin account creation: %w", err)
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	if _, err := tx.Exec(ctx, `
		insert into accounts (id, created_at, plan, watch_limit, pro_trial_used, email_alerts)
		values ($1, $2, $3, $4, false, true)
	`, created.ID, created.CreatedAt, string(created.Plan), created.WatchLimit); err != nil {
		return Account{}, fmt.Errorf("insert account: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		insert into identities (issuer, subject, account_id, created_at)
		values ($1, $2, $3, $4)
		on conflict (issuer, subject) do nothing
	`, identity.Issuer, identity.Subject, created.ID, created.CreatedAt)
	if err != nil {
		return Account{}, fmt.Errorf("insert identity: %w", err)
	}
	if tag.RowsAffected() == 0 {
		account, err := s.lookup(ctx, identity)
		if err != nil {
			return Account{}, fmt.Errorf("look up concurrent identity: %w", err)
		}
		return account, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return Account{}, fmt.Errorf("commit account creation: %w", err)
	}
	return created, nil
}

func (s *PostgresStore) Get(ctx context.Context, id string) (Account, error) {
	if _, err := uuid.Parse(id); err != nil {
		return Account{}, ErrNotFound
	}
	account, err := s.scanAccount(s.pool.QueryRow(ctx, accountSelect+` where id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	return account, err
}

func (s *PostgresStore) GetByStripeCustomer(ctx context.Context, customerID string) (Account, error) {
	customerID = strings.TrimSpace(customerID)
	if customerID == "" {
		return Account{}, ErrNotFound
	}
	account, err := s.scanAccount(s.pool.QueryRow(ctx, accountSelect+` where stripe_customer_id = $1`, customerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	return account, err
}

func (s *PostgresStore) SetPlan(ctx context.Context, id string, plan domain.Plan, customerID, subscriptionID string) (Account, error) {
	watchLimit := domain.FreeWatchLimit
	if domain.IsPaidPlan(plan) {
		watchLimit = -1
	}
	_, err := s.pool.Exec(ctx, `
		update accounts
		set plan = $2,
		    watch_limit = $3,
		    stripe_customer_id = case when $4 <> '' then $4 else stripe_customer_id end,
		    stripe_subscription_id = case
		        when $2 = 'free' then null
		        when $5 <> '' then $5
		        else stripe_subscription_id
		    end
		where id = $1
	`, id, string(plan), watchLimit, customerID, subscriptionID)
	if err != nil {
		return Account{}, err
	}
	return s.Get(ctx, id)
}

func (s *PostgresStore) MarkProTrialUsed(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `update accounts set pro_trial_used = true where id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) SetStripeCustomer(ctx context.Context, id, customerID string) error {
	tag, err := s.pool.Exec(ctx, `
		update accounts set stripe_customer_id = $2 where id = $1
	`, id, customerID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PostgresStore) SyncEmail(ctx context.Context, id, email string) (Account, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" {
		return s.Get(ctx, id)
	}
	_, err := s.pool.Exec(ctx, `update accounts set email = $2 where id = $1`, id, email)
	if err != nil {
		return Account{}, err
	}
	return s.Get(ctx, id)
}

func (s *PostgresStore) SetEmailAlerts(ctx context.Context, id string, enabled bool) (Account, error) {
	_, err := s.pool.Exec(ctx, `update accounts set email_alerts = $2 where id = $1`, id, enabled)
	if err != nil {
		return Account{}, err
	}
	return s.Get(ctx, id)
}

const accountSelect = `
	select id::text, created_at, plan, watch_limit, pro_trial_used,
	       coalesce(email, ''), email_alerts,
	       coalesce(stripe_customer_id, ''), coalesce(stripe_subscription_id, '')
	from accounts
`

func (s *PostgresStore) lookup(ctx context.Context, identity Identity) (Account, error) {
	return s.scanAccount(s.pool.QueryRow(ctx, `
		select a.id::text, a.created_at, a.plan, a.watch_limit, a.pro_trial_used,
		       coalesce(a.email, ''), a.email_alerts,
		       coalesce(a.stripe_customer_id, ''), coalesce(a.stripe_subscription_id, '')
		from identities i
		join accounts a on a.id = i.account_id
		where i.issuer = $1 and i.subject = $2
	`, identity.Issuer, identity.Subject))
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *PostgresStore) scanAccount(row rowScanner) (Account, error) {
	var account Account
	var plan string
	err := row.Scan(
		&account.ID, &account.CreatedAt, &plan, &account.WatchLimit, &account.ProTrialUsed,
		&account.Email, &account.EmailAlerts,
		&account.StripeCustomerID, &account.StripeSubscriptionID,
	)
	if err != nil {
		return Account{}, err
	}
	account.Plan = domain.Plan(plan)
	return account, nil
}

var _ Store = (*PostgresStore)(nil)
