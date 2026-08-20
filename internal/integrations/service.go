package integrations

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound = errors.New("webhook integration not found")
	ErrInvalid  = errors.New("invalid webhook integration")
)

var allowedEvents = map[string]struct{}{
	"case.created": {}, "case.updated": {}, "decision.proposed": {},
	"decision.approved": {}, "decision.rejected": {}, "decision.executed": {}, "decision.evaluated": {},
}

type Store interface {
	Create(context.Context, string, domain.WebhookIntegration) (domain.WebhookIntegration, error)
	List(context.Context, string) ([]domain.WebhookIntegration, error)
	Get(context.Context, string, string) (domain.WebhookIntegration, error)
	Delete(context.Context, string, string) error
	RecordDelivery(context.Context, string, domain.WebhookDelivery) error
}

type Service struct {
	store  Store
	master []byte
	http   *http.Client
	now    func() time.Time
}

func New(store Store, masterKey string) *Service {
	masterKey = strings.TrimSpace(masterKey)
	if store == nil || len(masterKey) < 32 {
		return nil
	}
	return &Service{store: store, master: []byte(masterKey), http: safeHTTPClient(), now: time.Now}
}

func (s *Service) Create(ctx context.Context, accountID string, input domain.CreateWebhookIntegration) (domain.WebhookIntegrationCreated, error) {
	input.Name = strings.TrimSpace(input.Name)
	input.URL = strings.TrimSpace(input.URL)
	input.Events = normalizeEvents(input.Events)
	if input.Name == "" || len(input.Events) == 0 {
		return domain.WebhookIntegrationCreated{}, fmt.Errorf("%w: name and at least one supported event are required", ErrInvalid)
	}
	if err := validateDestination(input.URL); err != nil {
		return domain.WebhookIntegrationCreated{}, err
	}
	now := s.now().UTC()
	item := domain.WebhookIntegration{ID: uuid.NewString(), Name: input.Name, URL: input.URL, Events: input.Events, Enabled: true, CreatedAt: now, UpdatedAt: now}
	created, err := s.store.Create(ctx, accountID, item)
	if err != nil {
		return domain.WebhookIntegrationCreated{}, err
	}
	return domain.WebhookIntegrationCreated{Integration: created, SigningSecret: s.signingSecret(accountID, created.ID)}, nil
}

func (s *Service) List(ctx context.Context, accountID string) ([]domain.WebhookIntegration, error) {
	return s.store.List(ctx, accountID)
}

func (s *Service) Delete(ctx context.Context, accountID, id string) error {
	return s.store.Delete(ctx, accountID, id)
}

func (s *Service) Test(ctx context.Context, accountID, id string) (domain.WebhookDelivery, error) {
	item, err := s.store.Get(ctx, accountID, id)
	if err != nil {
		return domain.WebhookDelivery{}, err
	}
	return s.deliver(ctx, accountID, item, "integration.test", map[string]any{"message": "SkyVisor webhook test"})
}

func (s *Service) Dispatch(ctx context.Context, accountID, eventType string, payload any) {
	items, err := s.store.List(ctx, accountID)
	if err != nil {
		return
	}
	for _, item := range items {
		if item.Enabled && subscribes(item.Events, eventType) {
			_, _ = s.deliver(ctx, accountID, item, eventType, payload)
		}
	}
}

func (s *Service) deliver(ctx context.Context, accountID string, item domain.WebhookIntegration, eventType string, payload any) (domain.WebhookDelivery, error) {
	delivery := domain.WebhookDelivery{ID: uuid.NewString(), IntegrationID: item.ID, EventType: eventType, Status: "failed", AttemptedAt: s.now().UTC()}
	envelope := map[string]any{"id": delivery.ID, "type": eventType, "occurred_at": delivery.AttemptedAt, "data": payload}
	body, err := json.Marshal(envelope)
	if err != nil {
		return delivery, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, item.URL, bytes.NewReader(body))
	if err != nil {
		return delivery, err
	}
	mac := hmac.New(sha256.New, []byte(s.signingSecret(accountID, item.ID)))
	_, _ = mac.Write(body)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "SkyVisor-Webhooks/1.0")
	request.Header.Set("X-SkyVisor-Event", eventType)
	request.Header.Set("X-SkyVisor-Delivery", delivery.ID)
	request.Header.Set("X-SkyVisor-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	response, callErr := s.http.Do(request)
	if callErr != nil {
		delivery.Error = callErr.Error()
		_ = s.store.RecordDelivery(context.WithoutCancel(ctx), accountID, delivery)
		return delivery, callErr
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	_ = response.Body.Close()
	delivery.StatusCode = response.StatusCode
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		delivery.Status = "delivered"
	} else {
		delivery.Error = "destination returned " + response.Status
	}
	if err := s.store.RecordDelivery(context.WithoutCancel(ctx), accountID, delivery); err != nil {
		return delivery, err
	}
	if delivery.Status != "delivered" {
		return delivery, errors.New(delivery.Error)
	}
	return delivery, nil
}

func (s *Service) signingSecret(accountID, integrationID string) string {
	mac := hmac.New(sha256.New, s.master)
	_, _ = io.WriteString(mac, accountID+":"+integrationID)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func normalizeEvents(values []string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if _, allowed := allowedEvents[value]; !allowed {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func validateDestination(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return fmt.Errorf("%w: destination must be an absolute HTTPS URL without credentials or fragments", ErrInvalid)
	}
	if ip := net.ParseIP(parsed.Hostname()); ip != nil && !publicIP(ip) {
		return fmt.Errorf("%w: private and loopback destinations are not allowed", ErrInvalid)
	}
	if strings.EqualFold(parsed.Hostname(), "localhost") {
		return fmt.Errorf("%w: private and loopback destinations are not allowed", ErrInvalid)
	}
	return nil
}

func safeHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if publicIP(ip) {
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
		}
		return nil, errors.New("webhook destination resolved only to private or reserved addresses")
	}}
	return &http.Client{Transport: transport, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func publicIP(ip net.IP) bool {
	return !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.IsUnspecified() && !ip.IsMulticast()
}

func subscribes(events []string, event string) bool {
	for _, value := range events {
		if value == event {
			return true
		}
	}
	return false
}

type MemoryStore struct {
	mu         sync.RWMutex
	items      map[string]integrationRecord
	deliveries []domain.WebhookDelivery
}

type integrationRecord struct {
	accountID string
	item      domain.WebhookIntegration
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{items: make(map[string]integrationRecord)} }

func (s *MemoryStore) Create(_ context.Context, accountID string, item domain.WebhookIntegration) (domain.WebhookIntegration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[item.ID] = integrationRecord{accountID, item}
	return item, nil
}

func (s *MemoryStore) List(_ context.Context, accountID string) ([]domain.WebhookIntegration, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []domain.WebhookIntegration{}
	for _, rec := range s.items {
		if rec.accountID == accountID {
			item := rec.item
			item.Events = append([]string(nil), item.Events...)
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *MemoryStore) Get(_ context.Context, accountID, id string) (domain.WebhookIntegration, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.items[id]
	if !ok || rec.accountID != accountID {
		return domain.WebhookIntegration{}, ErrNotFound
	}
	return rec.item, nil
}

func (s *MemoryStore) Delete(_ context.Context, accountID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.items[id]
	if !ok || rec.accountID != accountID {
		return ErrNotFound
	}
	delete(s.items, id)
	return nil
}

func (s *MemoryStore) RecordDelivery(_ context.Context, accountID string, d domain.WebhookDelivery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.items[d.IntegrationID]
	if !ok || rec.accountID != accountID {
		return ErrNotFound
	}
	rec.item.LastDeliveryStatus = d.Status
	rec.item.LastDeliveryAt = &d.AttemptedAt
	rec.item.UpdatedAt = d.AttemptedAt
	s.items[d.IntegrationID] = rec
	s.deliveries = append(s.deliveries, d)
	return nil
}

type PostgresStore struct{ pool *pgxpool.Pool }

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore { return &PostgresStore{pool: pool} }
func (s *PostgresStore) Create(ctx context.Context, accountID string, item domain.WebhookIntegration) (domain.WebhookIntegration, error) {
	events, _ := json.Marshal(item.Events)
	_, err := s.pool.Exec(ctx, `insert into webhook_integrations (id,account_id,name,url,events,enabled,created_at,updated_at) values ($1,$2,$3,$4,$5,$6,$7,$8)`, item.ID, accountID, item.Name, item.URL, events, item.Enabled, item.CreatedAt, item.UpdatedAt)
	return item, err
}

func (s *PostgresStore) List(ctx context.Context, accountID string) ([]domain.WebhookIntegration, error) {
	rows, err := s.pool.Query(ctx, webhookSelect+` where account_id=$1 order by created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.WebhookIntegration{}
	for rows.Next() {
		item, err := scanWebhook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *PostgresStore) Get(ctx context.Context, accountID, id string) (domain.WebhookIntegration, error) {
	item, err := scanWebhook(s.pool.QueryRow(ctx, webhookSelect+` where account_id=$1 and id=$2`, accountID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.WebhookIntegration{}, ErrNotFound
	}
	return item, err
}

func (s *PostgresStore) Delete(ctx context.Context, accountID, id string) error {
	tag, err := s.pool.Exec(ctx, `delete from webhook_integrations where account_id=$1 and id=$2`, accountID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (s *PostgresStore) RecordDelivery(ctx context.Context, accountID string, d domain.WebhookDelivery) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err = tx.Exec(ctx, `insert into webhook_deliveries (id,integration_id,account_id,event_type,status,status_code,error,attempted_at) values ($1,$2,$3,$4,$5,$6,$7,$8)`, d.ID, d.IntegrationID, accountID, d.EventType, d.Status, d.StatusCode, d.Error, d.AttemptedAt); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update webhook_integrations set last_delivery_status=$3,last_delivery_at=$4,updated_at=$4 where account_id=$1 and id=$2`, accountID, d.IntegrationID, d.Status, d.AttemptedAt); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const webhookSelect = `select id::text,name,url,events,enabled,last_delivery_status,last_delivery_at,created_at,updated_at from webhook_integrations`

func scanWebhook(row interface{ Scan(...any) error }) (domain.WebhookIntegration, error) {
	var item domain.WebhookIntegration
	var events []byte
	err := row.Scan(&item.ID, &item.Name, &item.URL, &events, &item.Enabled, &item.LastDeliveryStatus, &item.LastDeliveryAt, &item.CreatedAt, &item.UpdatedAt)
	if err != nil {
		return item, err
	}
	err = json.Unmarshal(events, &item.Events)
	return item, err
}

var (
	_ Store = (*MemoryStore)(nil)
	_ Store = (*PostgresStore)(nil)
)
