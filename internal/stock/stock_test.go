package stock

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// server fails the first `failures` requests with 503, then serves RL1 and
// reports everything else as not found.
func server(t *testing.T, failures int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n <= failures {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":"service_unavailable","retry_after_seconds":2}`))
			return
		}
		var notFound []string
		for _, p := range strings.Split(r.URL.Query().Get("part_numbers"), ",") {
			if p != "RL1" {
				notFound = append(notFound, `"`+p+`"`)
			}
		}
		w.Write([]byte(`{"items":[{"part_number":"RL1","warehouses":{"DAL":5,"PHX":0,"ATL":2},"as_of":"2026-10-12T08:00:00-05:00"}],"not_found":[` +
			strings.Join(notFound, ",") + `]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// testClient records requested sleeps instead of sleeping.
func testClient(url string, sleeps *[]time.Duration) *Client {
	c := NewClient(url)
	c.Sleep = func(_ context.Context, d time.Duration) error {
		*sleeps = append(*sleeps, d)
		return nil
	}
	return c
}

func TestRetriesTransientFailuresThenSucceeds(t *testing.T) {
	srv, calls := server(t, 2)
	var sleeps []time.Duration
	res, err := testClient(srv.URL, &sleeps).Lookup(context.Background(), []string{"RL1", "RL9", "RL1"})
	if err != nil {
		t.Fatalf("should succeed on third attempt: %v", err)
	}
	if calls.Load() != 3 || res.Attempts != 3 || len(sleeps) != 2 {
		t.Fatalf("want 3 calls / 2 sleeps, got calls=%d attempts=%d sleeps=%v", calls.Load(), res.Attempts, sleeps)
	}
	if got := res.Items["RL1"].OnHand(); got != 7 {
		t.Fatalf("RL1 on hand = %d, want 7", got)
	}
	if !res.NotFound["RL9"] {
		t.Fatal("RL9 should be not found")
	}
}

func TestBackoffHonoursRetryAfterButIsCapped(t *testing.T) {
	srv, _ := server(t, 1)
	var sleeps []time.Duration
	c := testClient(srv.URL, &sleeps)
	c.MaxBackoff = 1500 * time.Millisecond
	if _, err := c.Lookup(context.Background(), []string{"RL1"}); err != nil {
		t.Fatal(err)
	}
	// Server asked for 2s; exponential alone would be ~250ms; cap is 1.5s.
	if len(sleeps) != 1 || sleeps[0] != 1500*time.Millisecond {
		t.Fatalf("want one 1.5s sleep, got %v", sleeps)
	}
}

func TestRetriesExhaustedReturnsUnavailable(t *testing.T) {
	srv, calls := server(t, 100)
	var sleeps []time.Duration
	_, err := testClient(srv.URL, &sleeps).Lookup(context.Background(), []string{"RL1"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
	if calls.Load() != 4 {
		t.Fatalf("want 4 attempts, got %d", calls.Load())
	}
}

func TestAttemptTimeoutIsRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select { // hang until the client gives up
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()
	var sleeps []time.Duration
	c := testClient(srv.URL, &sleeps)
	c.AttemptTimeout = 20 * time.Millisecond
	c.MaxAttempts = 2
	_, err := c.Lookup(context.Background(), []string{"RL1"})
	if !errors.Is(err, ErrUnavailable) || calls.Load() != 2 {
		t.Fatalf("want ErrUnavailable after 2 timed-out attempts, got err=%v calls=%d", err, calls.Load())
	}
}

func TestClientErrorIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	var sleeps []time.Duration
	_, err := testClient(srv.URL, &sleeps).Lookup(context.Background(), []string{"RL1"})
	if err == nil || errors.Is(err, ErrUnavailable) || calls.Load() != 1 {
		t.Fatalf("400 should fail fast without retry; err=%v calls=%d", err, calls.Load())
	}
}

func TestBatchesOverFiftyParts(t *testing.T) {
	srv, calls := server(t, 0)
	parts := make([]string, 0, 120)
	for i := range 120 {
		parts = append(parts, "P"+strings.Repeat("x", i%7)+string(rune('A'+i%26))+string(rune('a'+i/26)))
	}
	var sleeps []time.Duration
	res, err := testClient(srv.URL, &sleeps).Lookup(context.Background(), parts)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 || len(res.NotFound) != 120 {
		t.Fatalf("want 3 batches and 120 not found, got calls=%d notFound=%d", calls.Load(), len(res.NotFound))
	}
}
