package httpapi

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func gzipRequest(method, path, token string) *http.Request {
	request := authenticatedRequest(method, path, "", token)
	request.Header.Set("Accept-Encoding", "gzip")
	return request
}

func TestGeoJSONIsCompressed(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, gzipRequest(http.MethodGet, "/v1/situation/layers/sigmet.intl.geojson", "alice-token"))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}

	// This is the reason for compressing at all. A busy hazard layer is a few
	// hundred polygons of highly repetitive JSON, refetched every sixty
	// seconds by every open tab.
	if response.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", response.Header().Get("Content-Encoding"))
	}

	reader, err := gzip.NewReader(response.Body)
	if err != nil {
		t.Fatalf("the body is not valid gzip: %v", err)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(body), "FeatureCollection") {
		t.Errorf("decompressed body = %q", string(body))
	}
}

func TestJSONIsCompressed(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, gzipRequest(http.MethodGet, "/v1/situation/layers", "alice-token"))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}
	if response.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", response.Header().Get("Content-Encoding"))
	}
}

func TestUncompressedClientsStillGetPlainBodies(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	// No Accept-Encoding: a client that did not ask must not receive gzip.
	response := httptest.NewRecorder()
	router.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/v1/situation/layers", "", "alice-token"))
	if encoding := response.Header().Get("Content-Encoding"); encoding == "gzip" {
		t.Errorf("Content-Encoding = %q for a client that did not ask", encoding)
	}
	if !strings.Contains(response.Body.String(), "sigmet.intl") {
		t.Errorf("body = %q", response.Body.String())
	}
}

func TestEventStreamIsNeverCompressed(t *testing.T) {
	t.Parallel()
	router := testRouterWithSituation(t)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	request := gzipRequest(http.MethodGet, "/v1/events", "alice-token").WithContext(ctx)

	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		router.ServeHTTP(response, request)
		close(done)
	}()
	<-done

	// Compressing an event stream buffers it, so frames arrive in batches or
	// not at all and the connection looks hung. This is the single route where
	// the middleware must stay out of the way.
	if encoding := response.Header().Get("Content-Encoding"); encoding == "gzip" {
		t.Errorf("Content-Encoding = %q on an SSE stream", encoding)
	}
}
