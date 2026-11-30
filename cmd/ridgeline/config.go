package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Settings come from environment variables (names listed in .env.example).
// Unset variables use local-development defaults; a set but invalid value is
// an error, never silently replaced by a default.
type Settings struct {
	StockAPIURL      string
	StockTimeout     time.Duration
	StockMaxAttempts int
	StockBackoff     time.Duration
	StockMaxBackoff  time.Duration
	DataDir          string
	StorePath        string
	RulesPath        string
	Addr             string
}

func LoadSettings(getenv func(string) string) (Settings, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	s := Settings{
		StockAPIURL: str(getenv, "RIDGELINE_STOCK_API_URL", "http://localhost:8080"),
		DataDir:     str(getenv, "RIDGELINE_DATA_DIR", "data"),
		StorePath:   str(getenv, "RIDGELINE_STORE_PATH", "store/quotes.json"),
		RulesPath:   str(getenv, "RIDGELINE_RULES_PATH", "config/approval_rules.json"),
		Addr:        str(getenv, "RIDGELINE_ADDR", ":8000"),
	}
	var errs []string
	dur := func(key string, def time.Duration) time.Duration {
		v := strings.TrimSpace(getenv(key))
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Sprintf("%s=%q: want a positive duration like 2s or 250ms", key, v))
			return def
		}
		return d
	}
	s.StockTimeout = dur("RIDGELINE_STOCK_TIMEOUT", 2*time.Second)
	s.StockBackoff = dur("RIDGELINE_STOCK_BACKOFF", 250*time.Millisecond)
	s.StockMaxBackoff = dur("RIDGELINE_STOCK_MAX_BACKOFF", 2*time.Second)
	s.StockMaxAttempts = 4
	if v := strings.TrimSpace(getenv("RIDGELINE_STOCK_MAX_ATTEMPTS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 10 {
			errs = append(errs, fmt.Sprintf("RIDGELINE_STOCK_MAX_ATTEMPTS=%q: want an integer from 1 to 10", v))
		} else {
			s.StockMaxAttempts = n
		}
	}
	if s.StockBackoff > s.StockMaxBackoff {
		errs = append(errs, "RIDGELINE_STOCK_BACKOFF must not exceed RIDGELINE_STOCK_MAX_BACKOFF")
	}
	if len(errs) > 0 {
		return s, fmt.Errorf("invalid settings: %s", strings.Join(errs, "; "))
	}
	return s, nil
}

func str(getenv func(string) string, key, def string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return def
}
