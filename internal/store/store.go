// Package store is a single-file JSON store for quotes and the audit log.
//
// Every mutation holds one mutex, applies the change and the matching audit
// event together, and persists atomically (write temp file, fsync, rename),
// so a quote change is never saved without its audit record or vice versa.
//
// Production: Postgres, with quotes in a table guarded by optimistic locking
// (a version column) and the audit log in an append-only table (INSERT-only
// grants, no UPDATE/DELETE), exported to Ridgeline's log retention.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/model"
)

var ErrNotFound = errors.New("quote not found")

type data struct {
	Quotes map[string]model.Quote `json:"quotes"`
	Order  []string               `json:"order"` // insertion order
	Audit  []model.AuditEvent     `json:"audit"`
}

type Store struct {
	mu   sync.Mutex
	path string
	d    data
}

// Open loads path, creating an empty store if it does not exist.
func Open(path string) (*Store, error) {
	s := &Store{path: path, d: data{Quotes: map[string]model.Quote{}}}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, fmt.Errorf("read store: %w", err)
	}
	if err := json.Unmarshal(b, &s.d); err != nil {
		return nil, fmt.Errorf("parse store %s: %w", path, err)
	}
	if s.d.Quotes == nil {
		s.d.Quotes = map[string]model.Quote{}
	}
	return s, nil
}

// Get returns a copy of one quote.
func (s *Store) Get(id string) (model.Quote, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, ok := s.d.Quotes[id]
	if !ok {
		return model.Quote{}, false
	}
	return clone(q), true
}

// List returns copies of all quotes in the order they were received.
func (s *Store) List() []model.Quote {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]model.Quote, 0, len(s.d.Order))
	for _, id := range s.d.Order {
		out = append(out, clone(s.d.Quotes[id]))
	}
	return out
}

// Insert adds a new quote and its audit event. If the draft ID already
// exists (e.g. the extraction service retried), nothing is written and the
// existing quote is returned with inserted=false: retries are idempotent.
func (s *Store) Insert(q model.Quote, ev model.AuditEvent) (model.Quote, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.d.Quotes[q.DraftID]; ok {
		return clone(existing), false, nil
	}
	prev := s.d
	s.d = data{Quotes: copyMap(prev.Quotes), Order: append(append([]string{}, prev.Order...), q.DraftID), Audit: prev.Audit}
	s.d.Quotes[q.DraftID] = clone(q)
	s.appendAudit(q.DraftID, ev)
	if err := s.persist(); err != nil {
		s.d = prev // roll back the in-memory change; nothing half-saved
		return model.Quote{}, false, err
	}
	return clone(q), true, nil
}

// Update applies fn to a copy of the quote under the store lock. fn returns
// the audit event for the change, or an error to abort without writing.
// Because check-and-change happen under one lock, two concurrent approvals of
// the same quote cannot both succeed: the second sees the new status.
func (s *Store) Update(id string, fn func(q *model.Quote) (model.AuditEvent, error)) (model.Quote, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.d.Quotes[id]
	if !ok {
		return model.Quote{}, ErrNotFound
	}
	next := clone(cur)
	ev, err := fn(&next)
	if err != nil {
		return clone(cur), err
	}
	prev := s.d
	s.d = data{Quotes: copyMap(prev.Quotes), Order: prev.Order, Audit: prev.Audit}
	s.d.Quotes[id] = next
	s.appendAudit(id, ev)
	if err := s.persist(); err != nil {
		s.d = prev
		return clone(cur), err
	}
	return clone(next), nil
}

// Audit returns audit events for one quote, or all events if quoteID is "".
func (s *Store) Audit(quoteID string) []model.AuditEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.AuditEvent
	for _, e := range s.d.Audit {
		if quoteID == "" || e.QuoteID == quoteID {
			out = append(out, e)
		}
	}
	return out
}

func (s *Store) appendAudit(quoteID string, ev model.AuditEvent) {
	ev.Seq = int64(len(s.d.Audit) + 1)
	ev.QuoteID = quoteID
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	// Copy-on-write so a rolled-back append never leaks into prev.Audit.
	audit := make([]model.AuditEvent, len(s.d.Audit), len(s.d.Audit)+1)
	copy(audit, s.d.Audit)
	s.d.Audit = append(audit, ev)
}

func (s *Store) persist() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create store dir: %w", err)
	}
	b, err := json.MarshalIndent(s.d, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".store-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

// clone deep-copies a quote so callers can never mutate stored state.
func clone(q model.Quote) model.Quote {
	b, err := json.Marshal(q)
	if err != nil {
		panic(err) // model types always marshal
	}
	var out model.Quote
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

func copyMap(m map[string]model.Quote) map[string]model.Quote {
	out := make(map[string]model.Quote, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}
