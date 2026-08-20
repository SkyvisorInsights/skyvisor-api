package assistant

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/genai"
)

var ErrUnavailable = errors.New("assistant is not configured")

type Service interface {
	Ask(context.Context, string) (string, error)
	// AskGrounded answers a question with an explicit trip fact block. The
	// model must not invent status outside that block.
	AskGrounded(ctx context.Context, question, tripContext string) (string, error)
	Model() string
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

func (g *Gemini) Ask(ctx context.Context, question string) (string, error) {
	return g.generate(ctx, "You are SkyVisor, a concise travel assistant. Never invent live flight status. Clearly distinguish general guidance from provider data.", question)
}

func (g *Gemini) AskGrounded(ctx context.Context, question, tripContext string) (string, error) {
	user := "Trip facts:\n" + tripContext + "\n\nTraveler question:\n" + question
	return g.generate(ctx, groundedSystemPrompt, user)
}

func (g *Gemini) generate(ctx context.Context, system, user string) (string, error) {
	result, err := g.client.Models.GenerateContent(ctx, g.model, genai.Text(user), &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(system, genai.RoleUser),
		Temperature:       ptr(float32(0.3)),
	})
	if err != nil {
		return "", err
	}
	answer := strings.TrimSpace(result.Text())
	if answer == "" {
		return "", errors.New("assistant returned an empty response")
	}
	return answer, nil
}

func (g *Gemini) ExtractItinerary(ctx context.Context, text string) (Itinerary, error) {
	result, err := g.client.Models.GenerateContent(ctx, g.model, genai.Text(text), &genai.GenerateContentConfig{
		SystemInstruction: genai.NewContentFromText(itineraryPrompt, genai.RoleUser),
		Temperature:       ptr(float32(0)),
		ResponseMIMEType:  "application/json",
	})
	if err != nil {
		return Itinerary{}, err
	}
	return ParseItinerary(result.Text())
}

func ptr[T any](value T) *T { return &value }

var (
	_ Service  = (*Gemini)(nil)
	_ Importer = (*Gemini)(nil)
)
