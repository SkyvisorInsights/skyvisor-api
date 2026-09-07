// Package domain re-exports skyvisor-go-shared/domain so API internals keep a
// stable import path while the JSON contract lives in one module.
package domain

import shared "github.com/SkyvisorInsights/skyvisor-go-shared/domain"

type (
	FlightLive                = shared.FlightLive
	InboundAircraft           = shared.InboundAircraft
	Flight                    = shared.Flight
	SourceProvenance          = shared.SourceProvenance
	DataFreshness             = shared.DataFreshness
	ShareLink                 = shared.ShareLink
	PublicShare               = shared.PublicShare
	PushDevice                = shared.PushDevice
	RegisterDevice            = shared.RegisterDevice
	ConnectionRisk            = shared.ConnectionRisk
	TripSegment               = shared.TripSegment
	Trip                      = shared.Trip
	AutoWatchResult           = shared.AutoWatchResult
	AutoWatchSkipped          = shared.AutoWatchSkipped
	CreateTrip                = shared.CreateTrip
	AssistantRequest          = shared.AssistantRequest
	ImportTripRequest         = shared.ImportTripRequest
	AssistantResponse         = shared.AssistantResponse
	Plan                      = shared.Plan
	Entitlements              = shared.Entitlements
	Watch                     = shared.Watch
	CreateWatch               = shared.CreateWatch
	Preferences               = shared.Preferences
	StreamEvent               = shared.StreamEvent
	AgentInboxEvent           = shared.AgentInboxEvent
	AgentInboxPage            = shared.AgentInboxPage
	AckAgentInbox             = shared.AckAgentInbox
	AgentInboxAck             = shared.AgentInboxAck
	AirportBoard              = shared.AirportBoard
	AnalyticsQuery            = shared.AnalyticsQuery
	AnalyticsSummary          = shared.AnalyticsSummary
	RouteStat                 = shared.RouteStat
	AirportStat               = shared.AirportStat
	AnalyticsReport           = shared.AnalyticsReport
	WhatIfRequest             = shared.WhatIfRequest
	WhatIfResult              = shared.WhatIfResult
	LogisticsQuery            = shared.LogisticsQuery
	LogisticsDisruption       = shared.LogisticsDisruption
	LogisticsOverview         = shared.LogisticsOverview
	Team                      = shared.Team
	CreateTeam                = shared.CreateTeam
	JoinTeam                  = shared.JoinTeam
	UsageSnapshot             = shared.UsageSnapshot
	OperationsDashboard       = shared.OperationsDashboard
	OperationsSummary         = shared.OperationsSummary
	OperationsAttention       = shared.OperationsAttention
	OperationsWatch           = shared.OperationsWatch
	OperationsConnection      = shared.OperationsConnection
	OperationsFreshness       = shared.OperationsFreshness
	OperationalCase           = shared.OperationalCase
	OperationalAlternative    = shared.OperationalAlternative
	CreateOperationalCase     = shared.CreateOperationalCase
	UpdateOperationalCase     = shared.UpdateOperationalCase
	DecisionRecord            = shared.DecisionRecord
	CreateDecisionRecord      = shared.CreateDecisionRecord
	DecisionAction            = shared.DecisionAction
	RecordDecisionAction      = shared.RecordDecisionAction
	DecisionOutcome           = shared.DecisionOutcome
	RecordDecisionOutcome     = shared.RecordDecisionOutcome
	CaseAuditEvent            = shared.CaseAuditEvent
	OperationalCaseDetail     = shared.OperationalCaseDetail
	DecisionTrustMetrics      = shared.DecisionTrustMetrics
	TrustBreakdown            = shared.TrustBreakdown
	CreateTrustShare          = shared.CreateTrustShare
	TrustShareLink            = shared.TrustShareLink
	PublicTrustReport         = shared.PublicTrustReport
	WebhookIntegration        = shared.WebhookIntegration
	CreateWebhookIntegration  = shared.CreateWebhookIntegration
	WebhookIntegrationCreated = shared.WebhookIntegrationCreated
	WebhookDelivery           = shared.WebhookDelivery
)

const (
	RiskOK                      = shared.RiskOK
	RiskTight                   = shared.RiskTight
	RiskMissLikely              = shared.RiskMissLikely
	RiskUnknown                 = shared.RiskUnknown
	PlanFree                    = shared.PlanFree
	PlanPro                     = shared.PlanPro
	PlanBusiness                = shared.PlanBusiness
	FreeWatchLimit              = shared.FreeWatchLimit
	FreeAnalyticsWindowDays     = shared.FreeAnalyticsWindowDays
	ProAnalyticsWindowDays      = shared.ProAnalyticsWindowDays
	BusinessTeamSeatLimit       = shared.BusinessTeamSeatLimit
	UsageKindMCPRead            = shared.UsageKindMCPRead
	UsageKindMCPAction          = shared.UsageKindMCPAction
	UsageKindAssistant          = shared.UsageKindAssistant
	ClientHeaderMCP             = shared.ClientHeaderMCP
	ClientHeaderName            = shared.ClientHeaderName
	FreeMCPDailyReadLimit       = shared.FreeMCPDailyReadLimit
	FreeMCPDailyActionLimit     = shared.FreeMCPDailyActionLimit
	FreeAssistantDailyLimit     = shared.FreeAssistantDailyLimit
	ProMCPDailyReadLimit        = shared.ProMCPDailyReadLimit
	ProMCPDailyActionLimit      = shared.ProMCPDailyActionLimit
	ProAssistantDailyLimit      = shared.ProAssistantDailyLimit
	BusinessMCPDailyReadLimit   = shared.BusinessMCPDailyReadLimit
	BusinessMCPDailyActionLimit = shared.BusinessMCPDailyActionLimit
	BusinessAssistantDailyLimit = shared.BusinessAssistantDailyLimit
	TrustShareDefaultTTLHours   = shared.TrustShareDefaultTTLHours
	TrustShareMaxTTLHours       = shared.TrustShareMaxTTLHours
	TrustLowSampleThreshold     = shared.TrustLowSampleThreshold

	FreeSituationHistoryHours     = shared.FreeSituationHistoryHours
	ProSituationHistoryHours      = shared.ProSituationHistoryHours
	BusinessSituationHistoryHours = shared.BusinessSituationHistoryHours

	SituationTierCore     = shared.SituationTierCore
	SituationTierPro      = shared.SituationTierPro
	SituationTierBusiness = shared.SituationTierBusiness
)

var IsPaidPlan = shared.IsPaidPlan

type SituationLayer = shared.SituationLayer

type SituationEvent = shared.SituationEvent

type SituationNewsPage = shared.SituationNewsPage

type SituationDelta = shared.SituationDelta

type SituationPoint = shared.SituationPoint

type SituationPointBlock = shared.SituationPointBlock
