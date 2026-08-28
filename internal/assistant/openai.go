package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// OpenAICompatible talks to any /chat/completions endpoint: OpenRouter,
// OpenAI, Groq, or a local server. OpenRouter is the intended default; its
// model names look like "google/gemini-2.5-flash".
type OpenAICompatible struct {
	baseURL  string
	apiKey   string
	model    string
	provider string
	http     *http.Client
}

func NewOpenAICompatible(baseURL, apiKey, model string) (*OpenAICompatible, error) {
	return NewOpenAICompatibleAs("openrouter", baseURL, apiKey, model)
}

// NewOpenAICompatibleAs names the provider for error reporting, so a chain
// with two OpenRouter entries on different keys stays legible in the logs.
func NewOpenAICompatibleAs(provider, baseURL, apiKey, model string) (*OpenAICompatible, error) {
	if apiKey == "" {
		return nil, ErrUnavailable
	}
	if baseURL == "" || model == "" {
		return nil, errors.New("assistant base URL and model are required")
	}
	if provider == "" {
		provider = "openrouter"
	}
	return &OpenAICompatible{
		baseURL:  strings.TrimRight(baseURL, "/"),
		apiKey:   apiKey,
		model:    model,
		provider: provider,
		http:     &http.Client{Timeout: 60 * time.Second},
	}, nil
}

func (c *OpenAICompatible) Model() string { return c.model }

func (c *OpenAICompatible) answer(ctx context.Context, input chatRequest) (Answer, error) {
	text, err := c.complete(ctx, input)
	if err != nil {
		return Answer{}, err
	}
	return Answer{Text: text, Model: c.model}, nil
}

func (c *OpenAICompatible) Ask(ctx context.Context, question string) (Answer, error) {
	return c.answer(ctx, chatRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: "You are SkyVisor, a concise travel assistant. Never invent live flight status. Clearly distinguish general guidance from provider data."},
			{Role: "user", Content: question},
		},
		Temperature: 0.3,
	})
}

func (c *OpenAICompatible) AskGrounded(ctx context.Context, question, tripContext string) (Answer, error) {
	return c.answer(ctx, chatRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: groundedSystemPrompt},
			{Role: "user", Content: "Trip facts:\n" + tripContext + "\n\nTraveler question:\n" + question},
		},
		Temperature: 0.2,
	})
}

func (c *OpenAICompatible) ExtractItinerary(ctx context.Context, text string) (Itinerary, error) {
	answer, err := c.complete(ctx, chatRequest{
		Model: c.model,
		Messages: []chatMessage{
			{Role: "system", Content: itineraryPrompt},
			{Role: "user", Content: text},
		},
		Temperature:    0,
		ResponseFormat: &responseFormat{Type: "json_object"},
	})
	if err != nil {
		return Itinerary{}, err
	}
	return ParseItinerary(answer)
}

type chatRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	Temperature    float32         `json:"temperature"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responseFormat struct {
	Type string `json:"type"`
}

func (c *OpenAICompatible) complete(ctx context.Context, input chatRequest) (string, error) {
	payload, err := json.Marshal(input)
	if err != nil {
		return "", fmt.Errorf("encode chat request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("build chat request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+c.apiKey)
	request.Header.Set("Content-Type", "application/json")

	response, err := c.http.Do(request)
	if err != nil {
		return "", fmt.Errorf("call assistant provider: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<16))
		_ = response.Body.Close()
	}()
	if response.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 2048))
		return "", &ProviderError{
			Provider: c.provider,
			Model:    c.model,
			Status:   response.StatusCode,
			Body:     strings.TrimSpace(string(body)),
		}
	}

	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&completion); err != nil {
		return "", fmt.Errorf("decode assistant response: %w", err)
	}
	if len(completion.Choices) == 0 {
		return "", errors.New("assistant returned no choices")
	}
	answer := strings.TrimSpace(completion.Choices[0].Message.Content)
	if answer == "" {
		return "", errors.New("assistant returned an empty response")
	}
	return answer, nil
}

var (
	_ Service  = (*OpenAICompatible)(nil)
	_ Importer = (*OpenAICompatible)(nil)
)
