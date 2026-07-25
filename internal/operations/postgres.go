package operations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PostgresStore struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool, now: time.Now}
}

func (s *PostgresStore) CreateCase(ctx context.Context, accountID string, actor Actor, input domain.CreateOperationalCase) (domain.OperationalCase, error) {
	input = normalizeCaseInput(input)
	if err := validateCase(input); err != nil {
		return domain.OperationalCase{}, err
	}
	flightNumbers, err := json.Marshal(input.FlightNumbers)
	if err != nil {
		return domain.OperationalCase{}, fmt.Errorf("marshal flight numbers: %w", err)
	}
	alternatives, err := json.Marshal(input.ApprovedAlternates)
	if err != nil {
		return domain.OperationalCase{}, fmt.Errorf("marshal alternatives: %w", err)
	}
	now := s.now().UTC()
	item := domain.OperationalCase{
		ID: uuid.NewString(), Kind: input.Kind, Reference: input.Reference, Title: input.Title,
		Description: input.Description, TripID: input.TripID, FlightNumbers: input.FlightNumbers,
		Status: "open", Severity: input.Severity, Owner: input.Owner, EscalationPolicy: input.EscalationPolicy,
		HandoffDeadline: input.HandoffDeadline, SLADeadline: input.SLADeadline, SLACurrency: input.SLACurrency,
		SLAValueMinor: input.SLAValueMinor, FailureCostMinor: input.FailureCostMinor,
		ApprovedAlternates: input.ApprovedAlternates, CreatedAt: now, UpdatedAt: now,
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.OperationalCase{}, fmt.Errorf("begin create case: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = tx.Exec(ctx, `
		insert into operational_cases (
			id, account_id, kind, reference, title, description, trip_id, flight_numbers,
			status, severity, owner, escalation_policy, handoff_deadline, sla_deadline,
			sla_currency, sla_value_minor, failure_cost_minor, approved_alternatives,
			created_at, updated_at
		) values ($1, $2, $3, $4, $5, $6, nullif($7, '')::uuid, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
	`, item.ID, accountID, item.Kind, item.Reference, item.Title, item.Description, item.TripID, flightNumbers,
		item.Status, item.Severity, item.Owner, item.EscalationPolicy, item.HandoffDeadline, item.SLADeadline,
		item.SLACurrency, item.SLAValueMinor, item.FailureCostMinor, alternatives, item.CreatedAt, item.UpdatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return domain.OperationalCase{}, fmt.Errorf("%w: case reference already exists", ErrInvalid)
		}
		return domain.OperationalCase{}, fmt.Errorf("insert case: %w", err)
	}
	if err := appendAudit(ctx, tx, accountID, item.ID, actor, "case.created", map[string]any{"status": item.Status, "severity": item.Severity}, now); err != nil {
		return domain.OperationalCase{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.OperationalCase{}, fmt.Errorf("commit create case: %w", err)
	}
	return item, nil
}

func (s *PostgresStore) ListCases(ctx context.Context, accountID, status string) ([]domain.OperationalCase, error) {
	rows, err := s.pool.Query(ctx, caseSelect+`
		where account_id = $1 and ($2 = '' or status = $2)
		order by updated_at desc, id desc
	`, accountID, strings.ToLower(strings.TrimSpace(status)))
	if err != nil {
		return nil, fmt.Errorf("list cases: %w", err)
	}
	defer rows.Close()
	items := make([]domain.OperationalCase, 0)
	for rows.Next() {
		item, err := scanCase(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate cases: %w", err)
	}
	return items, nil
}

func (s *PostgresStore) GetCase(ctx context.Context, accountID, caseID string) (domain.OperationalCaseDetail, error) {
	item, err := scanCase(s.pool.QueryRow(ctx, caseSelect+` where account_id = $1 and id = $2`, accountID, caseID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.OperationalCaseDetail{}, ErrNotFound
	}
	if err != nil {
		return domain.OperationalCaseDetail{}, fmt.Errorf("get case: %w", err)
	}
	detail := domain.OperationalCaseDetail{Case: item, Decisions: []domain.DecisionRecord{}, Audit: []domain.CaseAuditEvent{}}
	rows, err := s.pool.Query(ctx, decisionSelect+` where account_id = $1 and case_id = $2 order by created_at`, accountID, caseID)
	if err != nil {
		return domain.OperationalCaseDetail{}, fmt.Errorf("list decisions: %w", err)
	}
	for rows.Next() {
		decision, scanErr := scanDecision(rows)
		if scanErr != nil {
			rows.Close()
			return domain.OperationalCaseDetail{}, scanErr
		}
		detail.Decisions = append(detail.Decisions, decision)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return domain.OperationalCaseDetail{}, fmt.Errorf("iterate decisions: %w", err)
	}
	rows.Close()
	auditRows, err := s.pool.Query(ctx, `
		select id::text, case_id::text, event_type, actor_id, actor_type, payload, created_at
		from case_audit_events where account_id = $1 and case_id = $2 order by created_at, id
	`, accountID, caseID)
	if err != nil {
		return domain.OperationalCaseDetail{}, fmt.Errorf("list audit: %w", err)
	}
	defer auditRows.Close()
	for auditRows.Next() {
		var event domain.CaseAuditEvent
		var payload []byte
		if err := auditRows.Scan(&event.ID, &event.CaseID, &event.Type, &event.ActorID, &event.ActorType, &payload, &event.CreatedAt); err != nil {
			return domain.OperationalCaseDetail{}, fmt.Errorf("scan audit: %w", err)
		}
		if err := json.Unmarshal(payload, &event.Payload); err != nil {
			return domain.OperationalCaseDetail{}, fmt.Errorf("decode audit payload: %w", err)
		}
		detail.Audit = append(detail.Audit, event)
	}
	if err := auditRows.Err(); err != nil {
		return domain.OperationalCaseDetail{}, fmt.Errorf("iterate audit: %w", err)
	}
	return detail, nil
}

func (s *PostgresStore) UpdateCase(ctx context.Context, accountID, caseID string, actor Actor, input domain.UpdateOperationalCase) (domain.OperationalCase, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.OperationalCase{}, fmt.Errorf("begin update case: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	item, err := scanCase(tx.QueryRow(ctx, caseSelect+` where account_id = $1 and id = $2 for update`, accountID, caseID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.OperationalCase{}, ErrNotFound
	}
	if err != nil {
		return domain.OperationalCase{}, fmt.Errorf("lock case: %w", err)
	}
	if err := applyCaseUpdate(&item, input); err != nil {
		return domain.OperationalCase{}, err
	}
	now := s.now().UTC()
	item.UpdatedAt = now
	if item.Status == "resolved" || item.Status == "closed" {
		item.ClosedAt = &now
	} else {
		item.ClosedAt = nil
	}
	alternatives, err := json.Marshal(item.ApprovedAlternates)
	if err != nil {
		return domain.OperationalCase{}, fmt.Errorf("marshal alternatives: %w", err)
	}
	_, err = tx.Exec(ctx, `
		update operational_cases set status = $3, severity = $4, owner = $5,
			escalation_policy = $6, handoff_deadline = $7, sla_deadline = $8,
			approved_alternatives = $9, updated_at = $10, closed_at = $11
		where account_id = $1 and id = $2
	`, accountID, caseID, item.Status, item.Severity, item.Owner, item.EscalationPolicy,
		item.HandoffDeadline, item.SLADeadline, alternatives, item.UpdatedAt, item.ClosedAt)
	if err != nil {
		return domain.OperationalCase{}, fmt.Errorf("update case: %w", err)
	}
	if err := appendAudit(ctx, tx, accountID, caseID, actor, "case.updated", map[string]any{"status": item.Status, "severity": item.Severity, "owner": item.Owner}, now); err != nil {
		return domain.OperationalCase{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.OperationalCase{}, fmt.Errorf("commit update case: %w", err)
	}
	return item, nil
}

func (s *PostgresStore) CreateDecision(ctx context.Context, accountID, caseID string, actor Actor, input domain.CreateDecisionRecord) (domain.DecisionRecord, error) {
	input = normalizeDecisionInput(input)
	if err := validateDecision(input); err != nil {
		return domain.DecisionRecord{}, err
	}
	now := s.now().UTC()
	if input.SignalObservedAt.IsZero() {
		input.SignalObservedAt = now
	}
	evidence, err := json.Marshal(input.Evidence)
	if err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("marshal evidence: %w", err)
	}
	item := domain.DecisionRecord{
		ID: uuid.NewString(), CaseID: caseID, SignalType: input.SignalType, SignalSource: input.SignalSource,
		SignalObservedAt: input.SignalObservedAt.UTC(), Evidence: input.Evidence, PredictionType: input.PredictionType,
		PredictedProbability: input.PredictedProbability, Confidence: input.Confidence, HorizonMinutes: input.HorizonMinutes,
		ModelVersion: input.ModelVersion, ScopeAirport: input.ScopeAirport, ScopeAirline: input.ScopeAirline, ScopeRoute: input.ScopeRoute,
		RecommendationType: input.RecommendationType, Recommendation: input.Recommendation, Rationale: input.Rationale,
		ProposedAction: input.ProposedAction, ApprovalRequired: input.ApprovalRequired, State: "proposed", CreatedAt: now, UpdatedAt: now,
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("begin create decision: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var exists bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from operational_cases where id = $1 and account_id = $2)`, caseID, accountID).Scan(&exists); err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("verify case: %w", err)
	}
	if !exists {
		return domain.DecisionRecord{}, ErrNotFound
	}
	_, err = tx.Exec(ctx, `
		insert into decision_records (
			id, case_id, account_id, signal_type, signal_source, signal_observed_at, evidence,
			prediction_type, predicted_probability, confidence, horizon_minutes, model_version,
			scope_airport, scope_airline, scope_route, recommendation_type, recommendation,
			rationale, proposed_action, approval_required, state, created_at, updated_at
		) values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)
	`, item.ID, item.CaseID, accountID, item.SignalType, item.SignalSource, item.SignalObservedAt, evidence,
		item.PredictionType, item.PredictedProbability, item.Confidence, item.HorizonMinutes, item.ModelVersion,
		item.ScopeAirport, item.ScopeAirline, item.ScopeRoute, item.RecommendationType, item.Recommendation,
		item.Rationale, item.ProposedAction, item.ApprovalRequired, item.State, item.CreatedAt, item.UpdatedAt)
	if err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("insert decision: %w", err)
	}
	if err := appendAudit(ctx, tx, accountID, caseID, actor, "decision.proposed", map[string]any{"decision_id": item.ID, "prediction_type": item.PredictionType, "recommendation": item.Recommendation}, now); err != nil {
		return domain.DecisionRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("commit create decision: %w", err)
	}
	return item, nil
}

func (s *PostgresStore) RecordAction(ctx context.Context, accountID, caseID, decisionID string, actor Actor, input domain.RecordDecisionAction) (domain.DecisionRecord, error) {
	decision := strings.ToLower(strings.TrimSpace(input.Decision))
	if decision != "approved" && decision != "rejected" && decision != "executed" {
		return domain.DecisionRecord{}, fmt.Errorf("%w: decision must be approved, rejected, or executed", ErrInvalid)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("begin record action: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	item, err := scanDecision(tx.QueryRow(ctx, decisionSelect+` where account_id = $1 and case_id = $2 and id = $3 for update`, accountID, caseID, decisionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.DecisionRecord{}, ErrNotFound
	}
	if err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("lock decision: %w", err)
	}
	if err := validateTransition(item.State, decision, item.ApprovalRequired); err != nil {
		return domain.DecisionRecord{}, err
	}
	now := s.now().UTC()
	item.State = decision
	item.UpdatedAt = now
	item.Action = &domain.DecisionAction{Decision: decision, ActionTaken: strings.TrimSpace(input.ActionTaken), ActorID: actor.ID, ActorType: actor.Type, Notes: strings.TrimSpace(input.Notes), ExternalRef: strings.TrimSpace(input.ExternalRef), OccurredAt: now}
	action, err := json.Marshal(item.Action)
	if err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("marshal action: %w", err)
	}
	if _, err := tx.Exec(ctx, `update decision_records set state = $4, action = $5, updated_at = $6 where account_id = $1 and case_id = $2 and id = $3`, accountID, caseID, decisionID, item.State, action, now); err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("update decision action: %w", err)
	}
	if err := appendAudit(ctx, tx, accountID, caseID, actor, "decision."+decision, map[string]any{"decision_id": decisionID, "action_taken": item.Action.ActionTaken, "external_ref": item.Action.ExternalRef}, now); err != nil {
		return domain.DecisionRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("commit action: %w", err)
	}
	return item, nil
}

func (s *PostgresStore) RecordOutcome(ctx context.Context, accountID, caseID, decisionID string, actor Actor, input domain.RecordDecisionOutcome) (domain.DecisionRecord, error) {
	input.PredictionResult = strings.ToLower(strings.TrimSpace(input.PredictionResult))
	input.ActionResult = strings.ToLower(strings.TrimSpace(input.ActionResult))
	if !validPredictionResult(input.PredictionResult) || !validActionResult(input.ActionResult) {
		return domain.DecisionRecord{}, fmt.Errorf("%w: unsupported outcome", ErrInvalid)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("begin record outcome: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	item, err := scanDecision(tx.QueryRow(ctx, decisionSelect+` where account_id = $1 and case_id = $2 and id = $3 for update`, accountID, caseID, decisionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.DecisionRecord{}, ErrNotFound
	}
	if err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("lock decision: %w", err)
	}
	if item.State == "rejected" {
		return domain.DecisionRecord{}, fmt.Errorf("%w: rejected decisions cannot be evaluated as actions", ErrInvalidTransition)
	}
	now := s.now().UTC()
	item.State = "evaluated"
	item.UpdatedAt = now
	item.Outcome = &domain.DecisionOutcome{PredictionResult: input.PredictionResult, ActionResult: input.ActionResult, Actual: input.Actual, AvoidedCostMinor: input.AvoidedCostMinor, Notes: strings.TrimSpace(input.Notes), OccurredAt: now}
	outcome, err := json.Marshal(item.Outcome)
	if err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("marshal outcome: %w", err)
	}
	if _, err := tx.Exec(ctx, `update decision_records set state = $4, outcome = $5, updated_at = $6 where account_id = $1 and case_id = $2 and id = $3`, accountID, caseID, decisionID, item.State, outcome, now); err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("update decision outcome: %w", err)
	}
	if err := appendAudit(ctx, tx, accountID, caseID, actor, "decision.evaluated", map[string]any{"decision_id": decisionID, "prediction_result": input.PredictionResult, "action_result": input.ActionResult, "avoided_cost_minor": input.AvoidedCostMinor}, now); err != nil {
		return domain.DecisionRecord{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.DecisionRecord{}, fmt.Errorf("commit outcome: %w", err)
	}
	return item, nil
}

func (s *PostgresStore) TrustMetrics(ctx context.Context, accountID string) (domain.DecisionTrustMetrics, error) {
	rows, err := s.pool.Query(ctx, decisionSelect+` where account_id = $1 order by created_at`, accountID)
	if err != nil {
		return domain.DecisionTrustMetrics{}, fmt.Errorf("query trust decisions: %w", err)
	}
	defer rows.Close()
	items := make([]domain.DecisionRecord, 0)
	for rows.Next() {
		item, err := scanDecision(rows)
		if err != nil {
			return domain.DecisionTrustMetrics{}, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return domain.DecisionTrustMetrics{}, fmt.Errorf("iterate trust decisions: %w", err)
	}
	caseRows, err := s.pool.Query(ctx, `select id::text, coalesce(sla_currency, '') from operational_cases where account_id = $1`, accountID)
	if err != nil {
		return domain.DecisionTrustMetrics{}, fmt.Errorf("query trust case currencies: %w", err)
	}
	defer caseRows.Close()
	currencyByCase := make(map[string]string)
	for caseRows.Next() {
		var id, currency string
		if err := caseRows.Scan(&id, &currency); err != nil {
			return domain.DecisionTrustMetrics{}, fmt.Errorf("scan trust case currency: %w", err)
		}
		currencyByCase[id] = currency
	}
	if err := caseRows.Err(); err != nil {
		return domain.DecisionTrustMetrics{}, fmt.Errorf("iterate trust case currencies: %w", err)
	}
	return calculateTrust(items, currencyByCase, s.now().UTC()), nil
}

const caseSelect = `
	select id::text, kind, reference, title, description, coalesce(trip_id::text, ''),
		flight_numbers, status, severity, owner, escalation_policy, handoff_deadline,
		sla_deadline, sla_currency, sla_value_minor, failure_cost_minor,
		approved_alternatives, created_at, updated_at, closed_at
	from operational_cases`

const decisionSelect = `
	select id::text, case_id::text, signal_type, signal_source, signal_observed_at, evidence,
		prediction_type, predicted_probability, confidence, horizon_minutes, model_version,
		scope_airport, scope_airline, scope_route, recommendation_type, recommendation,
		rationale, proposed_action, approval_required, state, action, outcome, created_at, updated_at
	from decision_records`

type rowScanner interface {
	Scan(...any) error
}

func scanCase(row rowScanner) (domain.OperationalCase, error) {
	var item domain.OperationalCase
	var flightNumbers, alternatives []byte
	err := row.Scan(&item.ID, &item.Kind, &item.Reference, &item.Title, &item.Description, &item.TripID,
		&flightNumbers, &item.Status, &item.Severity, &item.Owner, &item.EscalationPolicy,
		&item.HandoffDeadline, &item.SLADeadline, &item.SLACurrency, &item.SLAValueMinor,
		&item.FailureCostMinor, &alternatives, &item.CreatedAt, &item.UpdatedAt, &item.ClosedAt)
	if err != nil {
		return domain.OperationalCase{}, err
	}
	if err := json.Unmarshal(flightNumbers, &item.FlightNumbers); err != nil {
		return domain.OperationalCase{}, fmt.Errorf("decode flight numbers: %w", err)
	}
	if err := json.Unmarshal(alternatives, &item.ApprovedAlternates); err != nil {
		return domain.OperationalCase{}, fmt.Errorf("decode alternatives: %w", err)
	}
	return item, nil
}

func scanDecision(row rowScanner) (domain.DecisionRecord, error) {
	var item domain.DecisionRecord
	var evidence, action, outcome []byte
	err := row.Scan(&item.ID, &item.CaseID, &item.SignalType, &item.SignalSource, &item.SignalObservedAt,
		&evidence, &item.PredictionType, &item.PredictedProbability, &item.Confidence, &item.HorizonMinutes,
		&item.ModelVersion, &item.ScopeAirport, &item.ScopeAirline, &item.ScopeRoute,
		&item.RecommendationType, &item.Recommendation, &item.Rationale, &item.ProposedAction,
		&item.ApprovalRequired, &item.State, &action, &outcome, &item.CreatedAt, &item.UpdatedAt)
	if err != nil {
		return domain.DecisionRecord{}, err
	}
	if len(evidence) > 0 {
		if err := json.Unmarshal(evidence, &item.Evidence); err != nil {
			return domain.DecisionRecord{}, fmt.Errorf("decode evidence: %w", err)
		}
	}
	if len(action) > 0 {
		if err := json.Unmarshal(action, &item.Action); err != nil {
			return domain.DecisionRecord{}, fmt.Errorf("decode action: %w", err)
		}
	}
	if len(outcome) > 0 {
		if err := json.Unmarshal(outcome, &item.Outcome); err != nil {
			return domain.DecisionRecord{}, fmt.Errorf("decode outcome: %w", err)
		}
	}
	return item, nil
}

func applyCaseUpdate(item *domain.OperationalCase, input domain.UpdateOperationalCase) error {
	if input.Status != nil {
		value := strings.ToLower(strings.TrimSpace(*input.Status))
		if !validCaseStatus(value) {
			return fmt.Errorf("%w: unsupported status", ErrInvalid)
		}
		item.Status = value
	}
	if input.Severity != nil {
		value := strings.ToLower(strings.TrimSpace(*input.Severity))
		if !validSeverity(value) {
			return fmt.Errorf("%w: unsupported severity", ErrInvalid)
		}
		item.Severity = value
	}
	if input.Owner != nil {
		item.Owner = strings.TrimSpace(*input.Owner)
	}
	if input.EscalationPolicy != nil {
		item.EscalationPolicy = strings.TrimSpace(*input.EscalationPolicy)
	}
	if input.HandoffDeadline != nil {
		item.HandoffDeadline = utcTimePtr(*input.HandoffDeadline)
	}
	if input.SLADeadline != nil {
		item.SLADeadline = utcTimePtr(*input.SLADeadline)
	}
	if input.ApprovedAlternates != nil {
		item.ApprovedAlternates = normalizeAlternatives(*input.ApprovedAlternates)
	}
	return nil
}

func appendAudit(ctx context.Context, tx pgx.Tx, accountID, caseID string, actor Actor, eventType string, payload map[string]any, now time.Time) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal audit payload: %w", err)
	}
	_, err = tx.Exec(ctx, `
		insert into case_audit_events (id, case_id, account_id, event_type, actor_id, actor_type, payload, created_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8)
	`, uuid.NewString(), caseID, accountID, eventType, actor.ID, actor.Type, encoded, now)
	if err != nil {
		return fmt.Errorf("append case audit: %w", err)
	}
	return nil
}

var _ Store = (*PostgresStore)(nil)
