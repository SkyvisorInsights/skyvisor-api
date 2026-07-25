package operations

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
	"github.com/google/uuid"
)

var (
	ErrNotFound          = errors.New("operational record not found")
	ErrInvalid           = errors.New("invalid operational record")
	ErrInvalidTransition = errors.New("invalid decision transition")
)

type Actor struct {
	ID   string
	Type string
}

type Store interface {
	CreateCase(context.Context, string, Actor, domain.CreateOperationalCase) (domain.OperationalCase, error)
	ListCases(context.Context, string, string) ([]domain.OperationalCase, error)
	GetCase(context.Context, string, string) (domain.OperationalCaseDetail, error)
	UpdateCase(context.Context, string, string, Actor, domain.UpdateOperationalCase) (domain.OperationalCase, error)
	CreateDecision(context.Context, string, string, Actor, domain.CreateDecisionRecord) (domain.DecisionRecord, error)
	RecordAction(context.Context, string, string, string, Actor, domain.RecordDecisionAction) (domain.DecisionRecord, error)
	RecordOutcome(context.Context, string, string, string, Actor, domain.RecordDecisionOutcome) (domain.DecisionRecord, error)
	TrustMetrics(context.Context, string) (domain.DecisionTrustMetrics, error)
}

type MemoryStore struct {
	mu        sync.RWMutex
	cases     map[string]caseRecord
	decisions map[string]decisionRecord
	audit     map[string][]domain.CaseAuditEvent
	now       func() time.Time
}

type caseRecord struct {
	accountID string
	value     domain.OperationalCase
}

type decisionRecord struct {
	accountID string
	value     domain.DecisionRecord
}

type trustAggregate struct {
	evaluated     int
	successful    int
	falsePositive int
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		cases:     make(map[string]caseRecord),
		decisions: make(map[string]decisionRecord),
		audit:     make(map[string][]domain.CaseAuditEvent),
		now:       time.Now,
	}
}

func (s *MemoryStore) CreateCase(_ context.Context, accountID string, actor Actor, input domain.CreateOperationalCase) (domain.OperationalCase, error) {
	input = normalizeCaseInput(input)
	if err := validateCase(input); err != nil {
		return domain.OperationalCase{}, err
	}
	now := s.now().UTC()
	item := domain.OperationalCase{
		ID:                 uuid.NewString(),
		Kind:               input.Kind,
		Reference:          input.Reference,
		Title:              input.Title,
		Description:        input.Description,
		TripID:             input.TripID,
		FlightNumbers:      input.FlightNumbers,
		Status:             "open",
		Severity:           input.Severity,
		Owner:              input.Owner,
		EscalationPolicy:   input.EscalationPolicy,
		HandoffDeadline:    input.HandoffDeadline,
		SLADeadline:        input.SLADeadline,
		SLACurrency:        input.SLACurrency,
		SLAValueMinor:      input.SLAValueMinor,
		FailureCostMinor:   input.FailureCostMinor,
		ApprovedAlternates: input.ApprovedAlternates,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cases[item.ID] = caseRecord{accountID: accountID, value: item}
	s.appendAuditLocked(item.ID, actor, "case.created", map[string]any{"status": item.Status, "severity": item.Severity}, now)
	return cloneCase(item), nil
}

func (s *MemoryStore) ListCases(_ context.Context, accountID, status string) ([]domain.OperationalCase, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]domain.OperationalCase, 0)
	for _, rec := range s.cases {
		if rec.accountID != accountID || (status != "" && rec.value.Status != status) {
			continue
		}
		items = append(items, cloneCase(rec.value))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].UpdatedAt.After(items[j].UpdatedAt) })
	return items, nil
}

func (s *MemoryStore) GetCase(_ context.Context, accountID, caseID string) (domain.OperationalCaseDetail, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.cases[caseID]
	if !ok || rec.accountID != accountID {
		return domain.OperationalCaseDetail{}, ErrNotFound
	}
	detail := domain.OperationalCaseDetail{Case: cloneCase(rec.value)}
	for _, decision := range s.decisions {
		if decision.accountID == accountID && decision.value.CaseID == caseID {
			detail.Decisions = append(detail.Decisions, cloneDecision(decision.value))
		}
	}
	sort.Slice(detail.Decisions, func(i, j int) bool { return detail.Decisions[i].CreatedAt.Before(detail.Decisions[j].CreatedAt) })
	detail.Audit = append([]domain.CaseAuditEvent(nil), s.audit[caseID]...)
	return detail, nil
}

func (s *MemoryStore) UpdateCase(_ context.Context, accountID, caseID string, actor Actor, input domain.UpdateOperationalCase) (domain.OperationalCase, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.cases[caseID]
	if !ok || rec.accountID != accountID {
		return domain.OperationalCase{}, ErrNotFound
	}
	item := rec.value
	if input.Status != nil {
		status := strings.ToLower(strings.TrimSpace(*input.Status))
		if !validCaseStatus(status) {
			return domain.OperationalCase{}, fmt.Errorf("%w: unsupported status", ErrInvalid)
		}
		item.Status = status
	}
	if input.Severity != nil {
		severity := strings.ToLower(strings.TrimSpace(*input.Severity))
		if !validSeverity(severity) {
			return domain.OperationalCase{}, fmt.Errorf("%w: unsupported severity", ErrInvalid)
		}
		item.Severity = severity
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
	now := s.now().UTC()
	item.UpdatedAt = now
	if item.Status == "closed" || item.Status == "resolved" {
		item.ClosedAt = &now
	} else {
		item.ClosedAt = nil
	}
	s.cases[caseID] = caseRecord{accountID: accountID, value: item}
	s.appendAuditLocked(caseID, actor, "case.updated", map[string]any{"status": item.Status, "severity": item.Severity, "owner": item.Owner}, now)
	return cloneCase(item), nil
}

func (s *MemoryStore) CreateDecision(_ context.Context, accountID, caseID string, actor Actor, input domain.CreateDecisionRecord) (domain.DecisionRecord, error) {
	input = normalizeDecisionInput(input)
	if err := validateDecision(input); err != nil {
		return domain.DecisionRecord{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	caseRec, ok := s.cases[caseID]
	if !ok || caseRec.accountID != accountID {
		return domain.DecisionRecord{}, ErrNotFound
	}
	now := s.now().UTC()
	if input.SignalObservedAt.IsZero() {
		input.SignalObservedAt = now
	}
	item := domain.DecisionRecord{
		ID:                   uuid.NewString(),
		CaseID:               caseID,
		SignalType:           input.SignalType,
		SignalSource:         input.SignalSource,
		SignalObservedAt:     input.SignalObservedAt.UTC(),
		Evidence:             cloneMap(input.Evidence),
		PredictionType:       input.PredictionType,
		PredictedProbability: input.PredictedProbability,
		Confidence:           input.Confidence,
		HorizonMinutes:       input.HorizonMinutes,
		ModelVersion:         input.ModelVersion,
		ScopeAirport:         input.ScopeAirport,
		ScopeAirline:         input.ScopeAirline,
		ScopeRoute:           input.ScopeRoute,
		RecommendationType:   input.RecommendationType,
		Recommendation:       input.Recommendation,
		Rationale:            input.Rationale,
		ProposedAction:       input.ProposedAction,
		ApprovalRequired:     input.ApprovalRequired,
		State:                "proposed",
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	s.decisions[item.ID] = decisionRecord{accountID: accountID, value: item}
	s.appendAuditLocked(caseID, actor, "decision.proposed", map[string]any{"decision_id": item.ID, "prediction_type": item.PredictionType, "recommendation": item.Recommendation}, now)
	return cloneDecision(item), nil
}

func (s *MemoryStore) RecordAction(_ context.Context, accountID, caseID, decisionID string, actor Actor, input domain.RecordDecisionAction) (domain.DecisionRecord, error) {
	decision := strings.ToLower(strings.TrimSpace(input.Decision))
	if decision != "approved" && decision != "rejected" && decision != "executed" {
		return domain.DecisionRecord{}, fmt.Errorf("%w: decision must be approved, rejected, or executed", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.decisions[decisionID]
	if !ok || rec.accountID != accountID || rec.value.CaseID != caseID {
		return domain.DecisionRecord{}, ErrNotFound
	}
	if err := validateTransition(rec.value.State, decision, rec.value.ApprovalRequired); err != nil {
		return domain.DecisionRecord{}, err
	}
	now := s.now().UTC()
	item := rec.value
	item.State = decision
	item.Action = &domain.DecisionAction{
		Decision:    decision,
		ActionTaken: strings.TrimSpace(input.ActionTaken),
		ActorID:     actor.ID,
		ActorType:   actor.Type,
		Notes:       strings.TrimSpace(input.Notes),
		ExternalRef: strings.TrimSpace(input.ExternalRef),
		OccurredAt:  now,
	}
	item.UpdatedAt = now
	s.decisions[decisionID] = decisionRecord{accountID: accountID, value: item}
	s.appendAuditLocked(caseID, actor, "decision."+decision, map[string]any{"decision_id": decisionID, "action_taken": item.Action.ActionTaken, "external_ref": item.Action.ExternalRef}, now)
	return cloneDecision(item), nil
}

func (s *MemoryStore) RecordOutcome(_ context.Context, accountID, caseID, decisionID string, actor Actor, input domain.RecordDecisionOutcome) (domain.DecisionRecord, error) {
	input.PredictionResult = strings.ToLower(strings.TrimSpace(input.PredictionResult))
	input.ActionResult = strings.ToLower(strings.TrimSpace(input.ActionResult))
	if !validPredictionResult(input.PredictionResult) || !validActionResult(input.ActionResult) {
		return domain.DecisionRecord{}, fmt.Errorf("%w: unsupported outcome", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.decisions[decisionID]
	if !ok || rec.accountID != accountID || rec.value.CaseID != caseID {
		return domain.DecisionRecord{}, ErrNotFound
	}
	if rec.value.State == "rejected" {
		return domain.DecisionRecord{}, fmt.Errorf("%w: rejected decisions cannot be evaluated as actions", ErrInvalidTransition)
	}
	now := s.now().UTC()
	item := rec.value
	item.State = "evaluated"
	item.Outcome = &domain.DecisionOutcome{
		PredictionResult: input.PredictionResult,
		ActionResult:     input.ActionResult,
		Actual:           cloneMap(input.Actual),
		AvoidedCostMinor: input.AvoidedCostMinor,
		Notes:            strings.TrimSpace(input.Notes),
		OccurredAt:       now,
	}
	item.UpdatedAt = now
	s.decisions[decisionID] = decisionRecord{accountID: accountID, value: item}
	s.appendAuditLocked(caseID, actor, "decision.evaluated", map[string]any{"decision_id": decisionID, "prediction_result": input.PredictionResult, "action_result": input.ActionResult, "avoided_cost_minor": input.AvoidedCostMinor}, now)
	return cloneDecision(item), nil
}

func (s *MemoryStore) TrustMetrics(_ context.Context, accountID string) (domain.DecisionTrustMetrics, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]domain.DecisionRecord, 0)
	for _, rec := range s.decisions {
		if rec.accountID == accountID {
			items = append(items, rec.value)
		}
	}
	currencyByCase := make(map[string]string)
	for id, rec := range s.cases {
		if rec.accountID == accountID {
			currencyByCase[id] = rec.value.SLACurrency
		}
	}
	return calculateTrust(items, currencyByCase, s.now().UTC()), nil
}

func calculateTrust(items []domain.DecisionRecord, currencyByCase map[string]string, generatedAt time.Time) domain.DecisionTrustMetrics {
	metrics := domain.DecisionTrustMetrics{GeneratedAt: generatedAt}
	leadTimes := make([]float64, 0)
	breakdowns := make(map[string]*trustAggregate)
	currencies := make(map[string]struct{})
	var avoided int64
	for _, item := range items {
		if code := strings.ToUpper(strings.TrimSpace(currencyByCase[item.CaseID])); code != "" {
			currencies[code] = struct{}{}
		}
		metrics.TotalPredictions++
		if item.Action != nil && item.Action.Decision == "executed" {
			metrics.ExecutedActions++
		}
		if item.Outcome == nil {
			continue
		}
		outcome := item.Outcome
		if outcome.PredictionResult == "occurred" || outcome.PredictionResult == "not_occurred" {
			metrics.EvaluatedPredictions++
			if outcome.PredictionResult == "occurred" {
				metrics.SuccessfulPredictions++
			} else {
				metrics.FalsePositives++
			}
			lead := outcome.OccurredAt.Sub(item.SignalObservedAt).Minutes()
			if lead >= 0 {
				leadTimes = append(leadTimes, lead)
			}
			accumulateBreakdown(breakdowns, "airport", item.ScopeAirport, outcome.PredictionResult)
			accumulateBreakdown(breakdowns, "airline", item.ScopeAirline, outcome.PredictionResult)
			accumulateBreakdown(breakdowns, "route", item.ScopeRoute, outcome.PredictionResult)
		}
		if outcome.ActionResult == "succeeded" {
			metrics.SuccessfulActions++
		}
		avoided += outcome.AvoidedCostMinor
	}
	// Exactly one currency is aggregatable. Zero or many is not, and a
	// cross-currency sum must never be published.
	if len(currencies) == 1 {
		for code := range currencies {
			metrics.Currency = code
		}
		metrics.AvoidedCostMinor = avoided
	}
	metrics.Precision = ratio(metrics.SuccessfulPredictions, metrics.EvaluatedPredictions)
	metrics.FalsePositiveRate = ratio(metrics.FalsePositives, metrics.EvaluatedPredictions)
	metrics.ActionSuccessRate = ratio(metrics.SuccessfulActions, metrics.ExecutedActions)
	metrics.MedianLeadTimeMinutes = median(leadTimes)
	for key, value := range breakdowns {
		parts := strings.SplitN(key, "\x00", 2)
		metrics.Breakdowns = append(metrics.Breakdowns, domain.TrustBreakdown{
			Dimension: parts[0], Value: parts[1], Evaluated: value.evaluated,
			Precision: ratio(value.successful, value.evaluated), FalsePositiveRate: ratio(value.falsePositive, value.evaluated),
		})
	}
	sort.Slice(metrics.Breakdowns, func(i, j int) bool {
		if metrics.Breakdowns[i].Dimension == metrics.Breakdowns[j].Dimension {
			return metrics.Breakdowns[i].Value < metrics.Breakdowns[j].Value
		}
		return metrics.Breakdowns[i].Dimension < metrics.Breakdowns[j].Dimension
	})
	return metrics
}

func (s *MemoryStore) appendAuditLocked(caseID string, actor Actor, eventType string, payload map[string]any, now time.Time) {
	s.audit[caseID] = append(s.audit[caseID], domain.CaseAuditEvent{
		ID: uuid.NewString(), CaseID: caseID, Type: eventType, ActorID: actor.ID,
		ActorType: actor.Type, Payload: payload, CreatedAt: now,
	})
}

func normalizeCaseInput(input domain.CreateOperationalCase) domain.CreateOperationalCase {
	input.Kind = strings.ToLower(strings.TrimSpace(input.Kind))
	input.Reference = strings.TrimSpace(input.Reference)
	input.Title = strings.TrimSpace(input.Title)
	input.Description = strings.TrimSpace(input.Description)
	input.TripID = strings.TrimSpace(input.TripID)
	input.Severity = strings.ToLower(strings.TrimSpace(input.Severity))
	if input.Severity == "" {
		input.Severity = "medium"
	}
	input.Owner = strings.TrimSpace(input.Owner)
	input.EscalationPolicy = strings.TrimSpace(input.EscalationPolicy)
	input.SLACurrency = strings.ToUpper(strings.TrimSpace(input.SLACurrency))
	input.FlightNumbers = normalizeStrings(input.FlightNumbers)
	input.ApprovedAlternates = normalizeAlternatives(input.ApprovedAlternates)
	return input
}

func validateCase(input domain.CreateOperationalCase) error {
	if input.Reference == "" || input.Title == "" {
		return fmt.Errorf("%w: reference and title are required", ErrInvalid)
	}
	switch input.Kind {
	case "shipment", "passenger", "crew", "aircraft", "other":
	default:
		return fmt.Errorf("%w: unsupported case kind", ErrInvalid)
	}
	if !validSeverity(input.Severity) || input.SLAValueMinor < 0 || input.FailureCostMinor < 0 {
		return fmt.Errorf("%w: invalid severity or financial value", ErrInvalid)
	}
	return nil
}

func normalizeDecisionInput(input domain.CreateDecisionRecord) domain.CreateDecisionRecord {
	input.SignalType = strings.TrimSpace(input.SignalType)
	input.SignalSource = strings.TrimSpace(input.SignalSource)
	input.PredictionType = strings.TrimSpace(input.PredictionType)
	input.ModelVersion = strings.TrimSpace(input.ModelVersion)
	input.ScopeAirport = strings.ToUpper(strings.TrimSpace(input.ScopeAirport))
	input.ScopeAirline = strings.ToUpper(strings.TrimSpace(input.ScopeAirline))
	input.ScopeRoute = strings.ToUpper(strings.TrimSpace(input.ScopeRoute))
	input.RecommendationType = strings.TrimSpace(input.RecommendationType)
	input.Recommendation = strings.TrimSpace(input.Recommendation)
	input.Rationale = strings.TrimSpace(input.Rationale)
	input.ProposedAction = strings.TrimSpace(input.ProposedAction)
	return input
}

func validateDecision(input domain.CreateDecisionRecord) error {
	if input.SignalType == "" || input.SignalSource == "" || input.PredictionType == "" || input.RecommendationType == "" || input.Recommendation == "" {
		return fmt.Errorf("%w: signal, prediction, and recommendation fields are required", ErrInvalid)
	}
	for _, value := range []*float64{input.PredictedProbability, input.Confidence} {
		if value != nil && (*value < 0 || *value > 1) {
			return fmt.Errorf("%w: probability and confidence must be between 0 and 1", ErrInvalid)
		}
	}
	if input.HorizonMinutes < 0 {
		return fmt.Errorf("%w: horizon cannot be negative", ErrInvalid)
	}
	return nil
}

func validateTransition(current, next string, approvalRequired bool) error {
	switch next {
	case "approved", "rejected":
		if current != "proposed" {
			return fmt.Errorf("%w: %s cannot follow %s", ErrInvalidTransition, next, current)
		}
	case "executed":
		if approvalRequired && current != "approved" {
			return fmt.Errorf("%w: approval is required before execution", ErrInvalidTransition)
		}
		if !approvalRequired && current != "proposed" && current != "approved" {
			return fmt.Errorf("%w: executed cannot follow %s", ErrInvalidTransition, current)
		}
	}
	return nil
}

func validCaseStatus(value string) bool {
	switch value {
	case "open", "monitoring", "action_required", "resolved", "closed":
		return true
	default:
		return false
	}
}

func validSeverity(value string) bool {
	switch value {
	case "low", "medium", "high", "critical":
		return true
	default:
		return false
	}
}

func validPredictionResult(value string) bool {
	return value == "occurred" || value == "not_occurred" || value == "unknown"
}

func validActionResult(value string) bool {
	return value == "succeeded" || value == "failed" || value == "no_action" || value == "unknown"
}

func normalizeStrings(values []string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToUpper(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func normalizeAlternatives(values []domain.OperationalAlternative) []domain.OperationalAlternative {
	out := make([]domain.OperationalAlternative, 0, len(values))
	for _, value := range values {
		value.ID = strings.TrimSpace(value.ID)
		if value.ID == "" {
			value.ID = uuid.NewString()
		}
		value.Kind = strings.ToLower(strings.TrimSpace(value.Kind))
		value.Label = strings.TrimSpace(value.Label)
		value.Details = strings.TrimSpace(value.Details)
		if value.Label != "" {
			out = append(out, value)
		}
	}
	return out
}

func cloneCase(value domain.OperationalCase) domain.OperationalCase {
	value.FlightNumbers = append([]string(nil), value.FlightNumbers...)
	value.ApprovedAlternates = append([]domain.OperationalAlternative(nil), value.ApprovedAlternates...)
	return value
}

func cloneDecision(value domain.DecisionRecord) domain.DecisionRecord {
	value.Evidence = cloneMap(value.Evidence)
	if value.Action != nil {
		copyAction := *value.Action
		value.Action = &copyAction
	}
	if value.Outcome != nil {
		copyOutcome := *value.Outcome
		copyOutcome.Actual = cloneMap(value.Outcome.Actual)
		value.Outcome = &copyOutcome
	}
	return value
}

func cloneMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	out := make(map[string]any, len(value))
	for key, item := range value {
		out[key] = item
	}
	return out
}

func utcTimePtr(value time.Time) *time.Time {
	value = value.UTC()
	return &value
}

func ratio(numerator, denominator int) float64 {
	if denominator == 0 {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

func median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sort.Float64s(values)
	middle := len(values) / 2
	if len(values)%2 == 1 {
		return values[middle]
	}
	return (values[middle-1] + values[middle]) / 2
}

func accumulateBreakdown(values map[string]*trustAggregate, dimension, value, result string) {
	if value == "" {
		return
	}
	key := dimension + "\x00" + value
	aggregate := values[key]
	if aggregate == nil {
		aggregate = &trustAggregate{}
		values[key] = aggregate
	}
	aggregate.evaluated++
	if result == "occurred" {
		aggregate.successful++
	} else {
		aggregate.falsePositive++
	}
}

var _ Store = (*MemoryStore)(nil)
