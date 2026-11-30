package main

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestSettingsDefaults(t *testing.T) {
	s, err := LoadSettings(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if s.StockAPIURL != "http://localhost:8080" || s.StockTimeout != 2*time.Second || s.StockMaxAttempts != 4 ||
		s.DataDir != "data" || s.StorePath != "store/quotes.json" {
		t.Fatalf("defaults: %+v", s)
	}
}

func TestSettingsOverrides(t *testing.T) {
	s, err := LoadSettings(env(map[string]string{
		"RIDGELINE_STOCK_API_URL": "http://stock:9000", "RIDGELINE_STOCK_TIMEOUT": "500ms",
		"RIDGELINE_STOCK_MAX_ATTEMPTS": "2", "RIDGELINE_STOCK_BACKOFF": "100ms", "RIDGELINE_STOCK_MAX_BACKOFF": "1s",
		"RIDGELINE_DATA_DIR": "/srv/data", "RIDGELINE_STORE_PATH": "/srv/store.json",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if s.StockAPIURL != "http://stock:9000" || s.StockTimeout != 500*time.Millisecond || s.StockMaxAttempts != 2 ||
		s.StockBackoff != 100*time.Millisecond || s.DataDir != "/srv/data" || s.StorePath != "/srv/store.json" {
		t.Fatalf("overrides: %+v", s)
	}
}

func TestSettingsInvalidValuesAreErrors(t *testing.T) {
	_, err := LoadSettings(env(map[string]string{
		"RIDGELINE_STOCK_TIMEOUT": "fast", "RIDGELINE_STOCK_MAX_ATTEMPTS": "0",
	}))
	if err == nil || !strings.Contains(err.Error(), "RIDGELINE_STOCK_TIMEOUT") || !strings.Contains(err.Error(), "RIDGELINE_STOCK_MAX_ATTEMPTS") {
		t.Fatalf("want both errors reported, got %v", err)
	}
}
