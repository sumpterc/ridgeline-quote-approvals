// Package api is the HTTP review-and-approve API. It is a thin layer: every
// role check and state change happens in the service package; this layer
// identifies the caller, decodes requests and maps errors to status codes.
//
// Identity: callers send their user ID in the X-User-ID header (a stub for
// the challenge). Production: Ridgeline SSO (OIDC) behind the gateway; the
// user ID and role come from a verified token, never from a client header.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"time"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/model"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/reporting"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/service"
)

const UserHeader = "X-User-ID"

const maxBody = 1 << 20 // 1 MiB; a draft is a few KB

type Server struct {
	Svc *service.Service
}

func New(svc *service.Service) *Server { return &Server{Svc: svc} }

// Handler returns the API routes.
//
//	GET   /health                   no auth; reporting age + malformed export rows
//	GET   /quotes?mine=true&status= list quotes; mine = waiting for the caller
//	GET   /quotes/{id}              one quote with lines, flags and approvals
//	POST  /quotes/{id}/approve      {"comment": "..."}
//	POST  /quotes/{id}/reject       {"comment": "..."} (reason required)
//	PATCH /quotes/{id}              edit: stubbed, returns 501 with explanation
//	GET   /quotes/{id}/audit        audit trail for one quote
//	GET   /audit                    audit trail for all quotes
//	POST  /drafts                   submit a new draft (quote specialists)
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /quotes", s.authed(s.listQuotes))
	mux.HandleFunc("GET /quotes/{id}", s.authed(s.getQuote))
	mux.HandleFunc("POST /quotes/{id}/approve", s.authed(s.decide(true)))
	mux.HandleFunc("POST /quotes/{id}/reject", s.authed(s.decide(false)))
	mux.HandleFunc("PATCH /quotes/{id}", s.authed(s.editQuote))
	mux.HandleFunc("GET /quotes/{id}/audit", s.authed(s.quoteAudit))
	mux.HandleFunc("GET /audit", s.authed(s.allAudit))
	mux.HandleFunc("POST /drafts", s.authed(s.submitDraft))
	return mux
}

type authedHandler func(w http.ResponseWriter, r *http.Request, userID string)

// authed requires a user ID that exists in the approvers directory. What the
// user may do is decided by the service, not here.
func (s *Server) authed(h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(UserHeader)
		if id == "" {
			writeError(w, http.StatusUnauthorized, UserHeader+" header is required")
			return
		}
		if _, err := s.Svc.User(id); err != nil {
			writeErr(w, err)
			return
		}
		h(w, r, id)
	}
}

func (s *Server) listQuotes(w http.ResponseWriter, r *http.Request, userID string) {
	var quotes []model.Quote
	if r.URL.Query().Get("mine") == "true" {
		var err error
		if quotes, err = s.Svc.Inbox(userID); err != nil {
			writeErr(w, err)
			return
		}
	} else {
		quotes = s.Svc.Store.List()
	}
	if st := r.URL.Query().Get("status"); st != "" {
		kept := quotes[:0]
		for _, q := range quotes {
			if q.Status == st {
				kept = append(kept, q)
			}
		}
		quotes = kept
	}
	out := make([]QuoteSummary, 0, len(quotes))
	for _, q := range quotes {
		out = append(out, summarize(q))
	}
	writeJSON(w, http.StatusOK, map[string]any{"quotes": out, "count": len(out)})
}

func (s *Server) getQuote(w http.ResponseWriter, r *http.Request, _ string) {
	q, ok := s.Svc.Store.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, service.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, q)
}

type decisionRequest struct {
	Comment string `json:"comment"`
}

func (s *Server) decide(approve bool) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, userID string) {
		var req decisionRequest
		if err := decodeBody(r, &req, true); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		id := r.PathValue("id")
		var (
			q   model.Quote
			err error
		)
		if approve {
			q, err = s.Svc.Approve(id, userID, req.Comment)
		} else {
			q, err = s.Svc.Reject(id, userID, req.Comment)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, q)
	}
}

func (s *Server) editQuote(w http.ResponseWriter, r *http.Request, userID string) {
	err := s.Svc.Edit(r.PathValue("id"), userID)
	if errors.Is(err, service.ErrNotImplemented) {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"error": err.Error(),
			"how_an_edit_would_work": []string{
				"only a quote specialist may edit, and only before final approval",
				"the changed lines or discount are applied to the stored draft",
				"pricing, stock checks, flags and routing are re-run, so a bigger discount can move the quote to a higher approval tier",
				"the quote returns to pending_specialist and earlier approvals are cleared, because they approved different numbers",
				"the audit log records before and after values for every changed field and the old and new routing",
			},
		})
		return
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeError(w, http.StatusInternalServerError, "edit unexpectedly succeeded")
}

func (s *Server) quoteAudit(w http.ResponseWriter, r *http.Request, _ string) {
	id := r.PathValue("id")
	if _, ok := s.Svc.Store.Get(id); !ok {
		writeErr(w, service.ErrNotFound)
		return
	}
	writeAudit(w, s.Svc.Store.Audit(id))
}

func (s *Server) allAudit(w http.ResponseWriter, _ *http.Request, _ string) {
	writeAudit(w, s.Svc.Store.Audit(""))
}

func writeAudit(w http.ResponseWriter, events []model.AuditEvent) {
	if events == nil {
		events = []model.AuditEvent{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "count": len(events)})
}

// submitDraft is for quote specialists. Production: the extraction team's
// service calls this with its own service credentials (mTLS / client
// credentials), and the submitter is recorded in the audit event.
func (s *Server) submitDraft(w http.ResponseWriter, r *http.Request, userID string) {
	u, _ := s.Svc.User(userID) // authed already checked it exists
	if u.Role != s.Svc.Engine.Rules.SpecialistRole {
		writeError(w, http.StatusForbidden, fmt.Sprintf("only a %s may submit drafts", s.Svc.Engine.Rules.SpecialistRole))
		return
	}
	var d model.Draft
	if err := decodeBody(r, &d, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	q, created, err := s.Svc.Ingest(r.Context(), d)
	if err != nil {
		writeErr(w, err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK // same draft_id re-sent: idempotent, nothing new created
	}
	writeJSON(w, status, q)
}

// Health reports whether the data behind pricing can be trusted. It is
// unauthenticated so monitoring can poll it; it exposes no quote data.
type Health struct {
	Status              string               `json:"status"` // ok | degraded
	Now                 time.Time            `json:"now"`
	RulesVersion        string               `json:"rules_version"`
	ReportingExportedAt time.Time            `json:"reporting_exported_at"`
	ReportingAgeHours   float64              `json:"reporting_age_hours"`
	ReportingStale      bool                 `json:"reporting_stale"`
	MalformedRows       []reporting.RowError `json:"malformed_export_rows"`
	QuotesByStatus      map[string]int       `json:"quotes_by_status"`
	Problems            []string             `json:"problems"`
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	e := s.Svc.Engine
	now := s.Svc.Now()
	age := e.DB.ExportAge(now)
	h := Health{
		Status: "ok", Now: now, RulesVersion: e.Rules.Version,
		ReportingExportedAt: e.DB.ExportedAt,
		ReportingAgeHours:   float64(int(age.Hours()*10)) / 10,
		ReportingStale:      age.Hours() > e.Rules.ReportingMaxAgeHours,
		MalformedRows:       append([]reporting.RowError{}, e.DB.Issues...),
		QuotesByStatus:      map[string]int{},
		Problems:            []string{},
	}
	sort.SliceStable(h.MalformedRows, func(i, j int) bool {
		a, b := h.MalformedRows[i], h.MalformedRows[j]
		return a.File < b.File || (a.File == b.File && a.Line < b.Line)
	})
	if h.ReportingStale {
		h.Problems = append(h.Problems, fmt.Sprintf("reporting export is %.1fh old (limit %.0fh); every new quote is flagged", h.ReportingAgeHours, e.Rules.ReportingMaxAgeHours))
	}
	if n := len(h.MalformedRows); n > 0 {
		h.Problems = append(h.Problems, fmt.Sprintf("%d malformed export row(s) skipped; quotes that use them are flagged for the specialist", n))
	}
	if len(h.Problems) > 0 {
		h.Status = "degraded"
	}
	for _, q := range s.Svc.Store.List() {
		h.QuotesByStatus[q.Status]++
	}
	// Degraded still returns 200: the service is up and flags affected quotes.
	writeJSON(w, http.StatusOK, h)
}

// QuoteSummary is the list view; GET /quotes/{id} returns the full quote.
type QuoteSummary struct {
	DraftID              string    `json:"draft_id"`
	CustomerID           string    `json:"customer_id"`
	Customer             string    `json:"customer_name,omitempty"`
	Region               string    `json:"region,omitempty"`
	Status               string    `json:"status"`
	Routing              string    `json:"routing"`
	NetTotal             float64   `json:"net_total"`
	EffectiveDiscountPct float64   `json:"effective_discount_pct"`
	SpecialistID         string    `json:"specialist_id,omitempty"`
	ApproverID           string    `json:"approver_id,omitempty"`
	FlagCount            int       `json:"flag_count"`
	DuplicateOf          string    `json:"duplicate_of,omitempty"`
	ReceivedAt           time.Time `json:"received_at"`
}

func summarize(q model.Quote) QuoteSummary {
	return QuoteSummary{
		DraftID: q.DraftID, CustomerID: q.CustomerID, Customer: q.Customer, Region: q.Region,
		Status: q.Status, Routing: q.Routing, NetTotal: float64(q.NetTotalCents) / 100,
		EffectiveDiscountPct: q.EffectiveDiscountPct, SpecialistID: q.SpecialistID,
		ApproverID: q.ApproverID, FlagCount: len(q.Flags), DuplicateOf: q.DuplicateOf,
		ReceivedAt: q.ReceivedAt,
	}
}

// --- helpers ---

func decodeBody(r *http.Request, v any, allowEmpty bool) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("invalid JSON body: %v", err)
	}
	return nil
}

// writeErr maps service errors to HTTP status codes.
func writeErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, service.ErrUnauthorized):
		code = http.StatusUnauthorized
	case errors.Is(err, service.ErrForbidden):
		code = http.StatusForbidden
	case errors.Is(err, service.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, service.ErrConflict):
		code = http.StatusConflict
	case errors.Is(err, service.ErrInvalid):
		code = http.StatusBadRequest
	case errors.Is(err, service.ErrNotImplemented):
		code = http.StatusNotImplemented
	}
	msg := err.Error()
	if code == http.StatusInternalServerError {
		log.Printf("api: internal error: %v", err)
		msg = "internal error" // don't leak internals (e.g. file paths) to callers
	}
	writeError(w, code, msg)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
