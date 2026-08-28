package assistant

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/genai"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

var ErrUnavailable = errors.New("assistant is not configured")

// Answer is a model response together with the model that produced it. A
// Chain picks the model per request, so the caller cannot know it up front.
type Answer struct {
	Text  string
	Model string
}

type Service interface {
	Ask(context.Context, string) (Answer, error)
	// AskGrounded answers a question with an explicit trip fact block. The
	// model must not invent status outside that block.
	AskGrounded(ctx context.Context, question, tripContext string) (Answer, error)
	// Model is the configured head of the chain, for logs and health output.
	// Use Answer.Model for what actually answered a given request.
	Model() string
}

type planKey struct{}

// WithPlan tags ctx with the caller's billing plan. A Chain uses it to start
// free accounts on free models instead of the paid head.
func WithPlan(ctx context.Context, plan domain.Plan) context.Context {
	return context.WithValue(ctx, planKey{}, plan)
}

// PlanFromContext returns the plan set by WithPlan, or PlanFree when absent.
// Defaulting to free means an un-tagged call path can never spend paid credit
// by accident.
func PlanFromContext(ctx context.Context) domain.Plan {
	plan, ok := ctx.Value(planKey{}).(domain.Plan)
	if !ok {
		return domain.PlanFree
	}
	return plan
}

type Gemini struct {
	client *genai.Client
	model  string
}

func NewGemini(ctx context.Context, apiKey, model string) (*Gemini, error) {
	if apiKey == "" {
		return nil, ErrUnavailable
	}
	client, err := genai.NewClient(ctx, &genai.ClientConfig{APIKey: apiKey, Backend: genai.BackendGeminiAPI})
	if err != nil {
		return nil, err
	}
	return &Gemini{client: client, model: model}, nil
}

func (g *Gemini) Model() string { return g.model }

func (g *Gemini) Ask(ctx context.Context, question string) (Answer, error) {
	return g.generate(ctx, "You are SkyVisor, a concise travel assistant. Never invent live flight status. Clearly distinguish general guidance from provider data.", question)
}

func (g *Gemini) AskGrounded(ctx context.Context, question, tripContext string) (Answer, error) {
	user := "Trip facts:\n" + tripContext + "\n\nTraveler question:\n" + question
	return g.generate(ctx, groundedSystemPrompt, user)
}

func (g *Gemini) generate(ctx context.Context, system, user string) (Answer, error) {
	result, err := g.client.Models.GenerateContent(ctx, g.model, genai.Text(user), &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(system, genai.RoleUser),
		Temperature:       ptr(float32(0.3)),
	})
	if err != nil {
		return Answer{}, g.wrap(err)
	}
	answer := strings.TrimSpace(result.Text())
	if answer == "" {
		return Answer{}, errors.New("assistant returned an empty response")
	}
	return Answer{Text: answer, Model: g.model}, nil
}

func (g *Gemini) ExtractItinerary(ctx context.Context, text string) (Itinerary, error) {
	result, err := g.client.Models.GenerateContent(ctx, g.model, genai.Text(text), &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(itineraryPrompt, genai.RoleUser),
		Temperature:       ptr(float32(0)),
		ResponseMIMEType:  "application/json",
	})
	if err != nil {
		return Itinerary{}, g.wrap(err)
	}
	return ParseItinerary(result.Text())
}

// wrap converts a genai transport error into a ProviderError so Failover can
// read the status. Non-API errors pass through untouched; Failover already
// treats those as worth retrying elsewhere.
func (g *Gemini) wrap(err error) error {
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		return &ProviderError{
			Provider: "gemini",
			Model:    g.model,
			Status:   apiErr.Code,
			Body:     apiErr.Message,
		}
	}
	return err
}

func ptr[T any](value T) *T { return &value }

var (
	_ Service  = (*Gemini)(nil)
	_ Importer = (*Gemini)(nil)
)
