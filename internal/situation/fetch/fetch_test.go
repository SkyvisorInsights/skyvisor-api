package fetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testClient() *Client { return New(5*time.Second, "skyvisor-test/1.0") }

func TestGetSendsTheUserAgent(t *testing.T) {
	var got string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("User-Agent")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	if _, err := testClient().Get(context.Background(), server.URL, DefaultLimit); err != nil {
		t.Fatalf("Get: %v", err)
	}
	// USGS, EMSC, GDACS and OurAirports throttle or block a default Go user
	// agent, so this is load-bearing rather than courtesy.
	if got != "skyvisor-test/1.0" {
		t.Errorf("User-Agent = %q", got)
	}
}

func TestGetRejectsNonSuccessStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadGateway)
	}))
	defer server.Close()

	// Treating a failure as an empty body would delete every live observation
	// on the next replace-mode write.
	if _, err := testClient().Get(context.Background(), server.URL, DefaultLimit); err == nil {
		t.Fatal("Get succeeded on a 502")
	}
}

func TestGetTruncatesAtTheLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	defer server.Close()

	body, err := testClient().Get(context.Background(), server.URL, 128)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	// A misbehaving upstream must not be able to exhaust memory.
	if len(body) != 128 {
		t.Errorf("read %d bytes, want 128", len(body))
	}
}

func TestGetConditionalSendsStoredValidators(t *testing.T) {
	var gotETag, gotModified string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotETag = r.Header.Get("If-None-Match")
		gotModified = r.Header.Get("If-Modified-Since")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	prev := Validators{ETag: `W/"abc"`, LastModified: "Wed, 27 Aug 2026 13:00:00 GMT"}
	if _, err := testClient().GetConditional(context.Background(), server.URL, prev, DefaultLimit); err != nil {
		t.Fatalf("GetConditional: %v", err)
	}
	if gotETag != `W/"abc"` {
		t.Errorf("If-None-Match = %q", gotETag)
	}
	if gotModified != "Wed, 27 Aug 2026 13:00:00 GMT" {
		t.Errorf("If-Modified-Since = %q", gotModified)
	}
}

func TestGetConditionalReportsNotModifiedOn304(t *testing.T) {
	var bodyReads int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyReads++
		w.WriteHeader(http.StatusNotModified)
	}))
	defer server.Close()

	result, err := testClient().GetConditional(context.Background(), server.URL,
		Validators{ETag: `W/"abc"`}, DefaultLimit)
	if err != nil {
		t.Fatalf("GetConditional: %v", err)
	}
	if !result.NotModified {
		t.Error("NotModified = false on a 304")
	}
	if len(result.Body) != 0 {
		t.Errorf("got %d body bytes on a 304, want 0", len(result.Body))
	}
	// The stored validators must survive a 304, or the next request stops being
	// conditional and the saving is lost after one hit.
	if result.Validators.ETag != `W/"abc"` {
		t.Errorf("ETag = %q, want it carried through", result.Validators.ETag)
	}
	if bodyReads != 1 {
		t.Errorf("server saw %d requests, want 1", bodyReads)
	}
}

func TestGetConditionalCapturesFreshValidators(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `W/"v2"`)
		w.Header().Set("Last-Modified", "Thu, 28 Aug 2026 09:00:00 GMT")
		_, _ = w.Write([]byte(`{"a":1}`))
	}))
	defer server.Close()

	result, err := testClient().GetConditional(context.Background(), server.URL, Validators{}, DefaultLimit)
	if err != nil {
		t.Fatalf("GetConditional: %v", err)
	}
	if result.NotModified {
		t.Error("NotModified = true on a 200")
	}
	if result.Validators.ETag != `W/"v2"` {
		t.Errorf("ETag = %q", result.Validators.ETag)
	}
	if result.Validators.LastModified != "Thu, 28 Aug 2026 09:00:00 GMT" {
		t.Errorf("LastModified = %q", result.Validators.LastModified)
	}
	if result.Validators.ContentHash == "" {
		t.Error("ContentHash is empty")
	}
}

func TestGetConditionalDetectsAnUnchangedBodyWithoutValidators(t *testing.T) {
	// GDELT, adsb.lol and CoinGecko serve no ETag at all. Hashing the body
	// cannot save the transfer, but it does save parsing and writing it again,
	// which is the expensive half at these sizes.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"unchanged":true}`))
	}))
	defer server.Close()

	client := testClient()
	first, err := client.GetConditional(context.Background(), server.URL, Validators{}, DefaultLimit)
	if err != nil {
		t.Fatalf("first GetConditional: %v", err)
	}
	if first.NotModified {
		t.Fatal("first fetch reported NotModified")
	}

	second, err := client.GetConditional(context.Background(), server.URL, first.Validators, DefaultLimit)
	if err != nil {
		t.Fatalf("second GetConditional: %v", err)
	}
	if !second.NotModified {
		t.Error("an identical body was not detected as unchanged")
	}
}

func TestGetConditionalReportsChangeWhenTheBodyDiffers(t *testing.T) {
	bodies := []string{`{"n":1}`, `{"n":2}`}
	var call int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(bodies[call]))
		call++
	}))
	defer server.Close()

	client := testClient()
	first, err := client.GetConditional(context.Background(), server.URL, Validators{}, DefaultLimit)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := client.GetConditional(context.Background(), server.URL, first.Validators, DefaultLimit)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second.NotModified {
		t.Error("a changed body was reported as unchanged")
	}
	if second.Validators.ContentHash == first.Validators.ContentHash {
		t.Error("ContentHash did not change with the body")
	}
}
