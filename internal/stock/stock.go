// Package stock is a read-only client for Ridgeline's hourly stock API.
//
// Every attempt has its own timeout; transient failures (503/5xx/429, network
// errors, timeouts) are retried with exponential backoff and jitter, honouring
// the API's retry_after_seconds up to MaxBackoff. When retries are exhausted
// the caller gets ErrUnavailable and marks the quote "stock unavailable"
// rather than blocking or guessing.
package stock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxBatch is the API's limit on part_numbers per request.
const MaxBatch = 50

// Reading is one part's stock snapshot.
type Reading struct {
	PartNumber string         `json:"part_number"`
	Warehouses map[string]int `json:"warehouses"`
	AsOf       time.Time      `json:"as_of"`
}

// OnHand is the total across all warehouses.
func (r Reading) OnHand() int {
	n := 0
	for _, q := range r.Warehouses {
		n += q
	}
	return n
}

// Result of a lookup. A part is in exactly one of Items or NotFound.
type Result struct {
	Items    map[string]Reading
	NotFound map[string]bool
	Attempts int // total HTTP attempts made, for audit/metrics
}

// Source is what the engine depends on, so tests can substitute a fake.
type Source interface {
	Lookup(ctx context.Context, parts []string) (Result, error)
}

// ErrUnavailable means the API could not be reached after all retries.
var ErrUnavailable = errors.New("stock API unavailable after retries")

type Client struct {
	BaseURL        string
	HTTP           *http.Client
	AttemptTimeout time.Duration
	MaxAttempts    int
	BaseBackoff    time.Duration
	MaxBackoff     time.Duration
	// Sleep waits between attempts; replaced in tests to avoid real delays.
	Sleep func(ctx context.Context, d time.Duration) error
}

// NewClient returns a client with production-sensible defaults.
func NewClient(baseURL string) *Client {
	return &Client{
		BaseURL:        strings.TrimRight(baseURL, "/"),
		HTTP:           &http.Client{},
		AttemptTimeout: 2 * time.Second,
		MaxAttempts:    4,
		BaseBackoff:    250 * time.Millisecond,
		MaxBackoff:     2 * time.Second,
		Sleep:          sleepCtx,
	}
}

// Lookup fetches readings for parts (deduplicated, batched by MaxBatch).
// It is all-or-nothing: if any batch fails after retries, it returns
// ErrUnavailable so the quote is clearly marked rather than half-checked.
func (c *Client) Lookup(ctx context.Context, parts []string) (Result, error) {
	res := Result{Items: map[string]Reading{}, NotFound: map[string]bool{}}
	uniq := dedupe(parts)
	for start := 0; start < len(uniq); start += MaxBatch {
		batch := uniq[start:min(start+MaxBatch, len(uniq))]
		body, attempts, err := c.fetchWithRetry(ctx, batch)
		res.Attempts += attempts
		if err != nil {
			return res, err
		}
		for _, it := range body.Items {
			res.Items[it.PartNumber] = it
		}
		for _, p := range body.NotFound {
			res.NotFound[p] = true
		}
		// Defensive: a part the API neither returned nor listed is not found.
		for _, p := range batch {
			if _, ok := res.Items[p]; !ok {
				res.NotFound[p] = true
			}
		}
	}
	return res, nil
}

type batchResponse struct {
	Items    []Reading `json:"items"`
	NotFound []string  `json:"not_found"`
}

// retryableError is a transient failure; retryAfter is the server's hint.
type retryableError struct {
	err        error
	retryAfter time.Duration
}

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

func (c *Client) fetchWithRetry(ctx context.Context, batch []string) (batchResponse, int, error) {
	var lastErr error
	for attempt := 1; attempt <= c.MaxAttempts; attempt++ {
		body, err := c.fetchOnce(ctx, batch)
		if err == nil {
			return body, attempt, nil
		}
		lastErr = err
		var re *retryableError
		if !errors.As(err, &re) {
			return batchResponse{}, attempt, fmt.Errorf("stock API: %w", err) // permanent, e.g. 400
		}
		if attempt == c.MaxAttempts {
			break
		}
		if err := c.Sleep(ctx, c.backoff(attempt, re.retryAfter)); err != nil {
			return batchResponse{}, attempt, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
	}
	return batchResponse{}, c.MaxAttempts, fmt.Errorf("%w (%d attempts): %v", ErrUnavailable, c.MaxAttempts, lastErr)
}

// backoff: exponential from BaseBackoff with ±20% jitter, at least the
// server's retry-after hint, never more than MaxBackoff.
func (c *Client) backoff(attempt int, retryAfter time.Duration) time.Duration {
	d := c.BaseBackoff << (attempt - 1)
	d = time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
	d = max(d, retryAfter)
	return min(d, c.MaxBackoff)
}

func (c *Client) fetchOnce(ctx context.Context, batch []string) (batchResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, c.AttemptTimeout)
	defer cancel()

	u := c.BaseURL + "/v1/stock?part_numbers=" + url.QueryEscape(strings.Join(batch, ","))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return batchResponse{}, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return batchResponse{}, &retryableError{err: err} // network error or timeout
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return batchResponse{}, &retryableError{err: err}
	}

	switch {
	case resp.StatusCode == http.StatusOK:
		var body batchResponse
		if err := json.Unmarshal(raw, &body); err != nil {
			return batchResponse{}, &retryableError{err: fmt.Errorf("decode response: %w", err)}
		}
		return body, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return batchResponse{}, &retryableError{
			err:        fmt.Errorf("HTTP %d", resp.StatusCode),
			retryAfter: retryAfter(resp, raw),
		}
	default:
		return batchResponse{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
}

// retryAfter reads the Retry-After header or the body's retry_after_seconds.
func retryAfter(resp *http.Response, raw []byte) time.Duration {
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	var body struct {
		RetryAfterSeconds float64 `json:"retry_after_seconds"`
	}
	if json.Unmarshal(raw, &body) == nil && body.RetryAfterSeconds > 0 {
		return time.Duration(body.RetryAfterSeconds * float64(time.Second))
	}
	return 0
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func dedupe(parts []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}
