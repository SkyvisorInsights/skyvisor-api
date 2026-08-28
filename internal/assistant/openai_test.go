package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOpenAICompatible(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var request chatRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		content := "General guidance only."
		if request.ResponseFormat != nil && request.ResponseFormat.Type == "json_object" {
			content = `{"name":"Lisbon to London","starts_at":"","segments":[{"flight_number":"TP1363","departure_iata":"LIS","arrival_iata":"LHR","departs_at":"","arrives_at":"","booking_reference":"ABC123","notes":""}]}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
	}))
	t.Cleanup(server.Close)

	client, err := NewOpenAICompatible(server.URL, "test-key", "google/gemini-2.5-flash")
	if err != nil {
		t.Fatalf("NewOpenAICompatible() error = %v", err)
	}
	ctx := context.Background()

	answer, err := client.Ask(ctx, "When should I leave for the airport?")
	if err != nil {
		t.Fatalf("Ask() error = %v", err)
	}
	if answer.Text != "General guidance only." {
		t.Fatalf("Ask() = %q", answer.Text)
	}
	if answer.Model != "google/gemini-2.5-flash" {
		t.Fatalf("Ask() model = %q", answer.Model)
	}

	itinerary, err := client.ExtractItinerary(ctx, "Booking ABC123 flight TP1363 LIS-LHR")
	if err != nil {
		t.Fatalf("ExtractItinerary() error = %v", err)
	}
	if len(itinerary.Segments) != 1 || itinerary.Segments[0].BookingReference != "ABC123" {
		t.Fatalf("ExtractItinerary() = %#v", itinerary)
	}

	if _, err := NewOpenAICompatible(server.URL, "", "model"); err == nil {
		t.Fatal("NewOpenAICompatible without key expected an error")
	}
}
