// Package fetch is the outbound HTTP helper shared by situation collectors.
//
// It is deliberately scoped to this package rather than made global. The rest
// of the codebase builds a client per integration by hand, which is reasonable
// at one caller each; situation has seventeen, and repeating the timeout,
// body-limit and user-agent discipline seventeen times is how one of them ends
// up missing it.
package fetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"time"
)

// DefaultLimit bounds a response body. Feeds that legitimately exceed it pass
// their own limit; the cap exists so a misbehaving upstream cannot exhaust
// memory.
const DefaultLimit = 2 << 20

// Client is a timeout-bounded HTTP client that always identifies itself.
type Client struct {
	http      *http.Client
	userAgent string
}

func New(timeout time.Duration, userAgent string) *Client {
	return &Client{
		http:      &http.Client{Timeout: timeout},
		userAgent: userAgent,
	}
}

// Get returns the response body, reading at most limit bytes.
//
// A non-2xx status is an error: treating a failure as an empty world would
// delete every live observation on the next replace-mode write.
func (c *Client) Get(ctx context.Context, url string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	// USGS, EMSC, GDACS and OurAirports all throttle or block a default Go
	// user agent, so this is load-bearing rather than courtesy.
	request.Header.Set("User-Agent", c.userAgent)
	request.Header.Set("Accept", "application/json, text/xml, text/csv, */*")

	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", url, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, limit))
		_ = response.Body.Close()
	}()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("get %s: unexpected status %d", url, response.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", url, err)
	}
	return body, nil
}

// Validators are the conditional-GET tokens carried between polls.
//
// ContentHash exists alongside the HTTP validators because several of these
// feeds serve neither an ETag nor a Last-Modified. Hashing the body cannot save
// the transfer, but it does save parsing and writing an unchanged payload
// again, which is the expensive half at these sizes.
type Validators struct {
	ETag         string
	LastModified string
	ContentHash  string
}

// Result is one conditional fetch.
type Result struct {
	Body        []byte
	Validators  Validators
	NotModified bool
}

// GetConditional fetches a URL, sending whatever validators the last poll
// produced and reporting whether anything actually changed.
//
// On a 304 the previous validators are carried through unchanged: dropping
// them would make the next request unconditional and the saving would last
// exactly one poll.
func (c *Client) GetConditional(ctx context.Context, url string, prev Validators, limit int64) (Result, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Result{}, fmt.Errorf("build request: %w", err)
	}
	request.Header.Set("User-Agent", c.userAgent)
	request.Header.Set("Accept", "application/json, text/xml, text/csv, */*")

	if prev.ETag != "" {
		request.Header.Set("If-None-Match", prev.ETag)
	}
	if prev.LastModified != "" {
		request.Header.Set("If-Modified-Since", prev.LastModified)
	}

	response, err := c.http.Do(request)
	if err != nil {
		return Result{}, fmt.Errorf("get %s: %w", url, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, limit))
		_ = response.Body.Close()
	}()

	if response.StatusCode == http.StatusNotModified {
		return Result{NotModified: true, Validators: prev}, nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return Result{}, fmt.Errorf("get %s: unexpected status %d", url, response.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, limit))
	if err != nil {
		return Result{}, fmt.Errorf("read %s: %w", url, err)
	}

	digest := sha256.Sum256(body)
	validators := Validators{
		ETag:         response.Header.Get("ETag"),
		LastModified: response.Header.Get("Last-Modified"),
		ContentHash:  hex.EncodeToString(digest[:]),
	}

	// An upstream that ignores conditional requests still gets to skip the
	// parse and the write when it hands back a byte-identical body.
	if prev.ContentHash != "" && prev.ContentHash == validators.ContentHash {
		return Result{NotModified: true, Validators: validators}, nil
	}
	return Result{Body: body, Validators: validators}, nil
}

// GetWithHeaders is Get with extra request headers.
//
// Exists for services that authenticate with headers rather than a query
// parameter, which is the better of the two: a credential in a URL ends up in
// access logs, in referrers, and in any error message that echoes the endpoint.
func (c *Client) GetWithHeaders(ctx context.Context, url string, headers http.Header, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	request.Header.Set("User-Agent", c.userAgent)
	request.Header.Set("Accept", "application/json, */*")
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}

	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", url, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, limit))
		_ = response.Body.Close()
	}()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("get %s: unexpected status %d", url, response.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", url, err)
	}
	return body, nil
}
