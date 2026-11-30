package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/engine"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/model"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/reporting"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/rules"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/stock"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/store"
)

var (
	cdt = time.FixedZone("CDT", -5*3600)
	now = time.Date(2026, 10, 12, 9, 30, 0, 0, cdt)
)

type okStock struct{}

func (okStock) Lookup(_ context.Context, parts []string) (stock.Result, error) {
	res := stock.Result{Items: map[string]stock.Reading{}, NotFound: map[string]bool{}, Attempts: 1}
	for _, p := range parts {
		res.Items[p] = stock.Reading{PartNumber: p, Warehouses: map[string]int{"DAL": 100}, AsOf: now.Add(-time.Hour)}
	}
	return res, nil
}

func newService(t *testing.T) (*Service, string) {
	t.Helper()
	cfg, err := rules.Load("../../config/approval_rules.json")
	if err != nil {
		t.Fatal(err)
	}
	db := &reporting.DB{
		ExportedAt: now.Add(-30 * time.Hour),
		Products:   map[string]reporting.Product{"RL1": {PartNumber: "RL1", Unit: "EA", ListPriceCents: 10000, Status: "active"}},
		Customers:  map[string]reporting.Customer{"CW": {ID: "CW", Region: "West"}},
		Contracts:  map[string][]reporting.Contract{},
		Approvers: rules.Directory{
			"U01": {ID: "U01", Role: "regional_manager", Region: "West", BackupID: "U04"},
			"U03": {ID: "U03", Role: "regional_manager", Region: "East", BackupID: "U04"},
			"U04": {ID: "U04", Role: "sales_operations_director", Region: "ALL", BackupID: "U05"},
			"U05": {ID: "U05", Role: "vp_sales", Region: "ALL"},
			"S01": {ID: "S01", Role: "quote_specialist", Region: "ALL"},
			"S02": {ID: "S02", Role: "quote_specialist", Region: "ALL"},
		},
		BadProducts: map[string]reporting.RowError{}, BadContracts: map[string]reporting.RowError{},
		BadCustomers: map[string]reporting.RowError{}, BadApprovers: map[string]reporting.RowError{},
	}
	e, err := engine.New(cfg, db, okStock{})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "db.json")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return New(e, st, func() time.Time { return now }), path
}

func draft(id, rfq string, disc float64, conf float64) model.Draft {
	return model.Draft{DraftID: id, RFQID: rfq, CustomerID: "CW", CreatedAt: now.Add(-10 * time.Minute), PreparedBy: "S01",
		ProposedDiscountPct: disc, Lines: []model.DraftLine{{Line: 1, PartNumber: "RL1", Quantity: 2, Unit: "EA", ExtractionConfidence: conf}}}
}

func ingest(t *testing.T, s *Service, d model.Draft) model.Quote {
	t.Helper()
	q, created, err := s.Ingest(context.Background(), d)
	if err != nil || !created {
		t.Fatalf("ingest %s: created=%v err=%v", d.DraftID, created, err)
	}
	return q
}

func TestSpecialistOnlyQuoteIsApprovedBySpecialist(t *testing.T) {
	s, _ := newService(t)
	ingest(t, s, draft("D1", "R1", 10, 0.97))
	q, err := s.Approve("D1", "S02", "")
	if err != nil || q.Status != model.StatusApproved {
		t.Fatalf("status=%s err=%v", q.Status, err)
	}
	audit := s.Store.Audit("D1")
	if len(audit) != 2 {
		t.Fatalf("want routed + approved events, got %d", len(audit))
	}
	ev := audit[1]
	if ev.Actor != "S02" || ev.Action != "specialist_approve" || ev.StatusBefore != model.StatusPendingSpecialist ||
		ev.StatusAfter != model.StatusApproved || !ev.At.Equal(now) {
		t.Fatalf("audit event: %+v", ev)
	}
}

func TestApproverRequiredFlowAndRoleChecks(t *testing.T) {
	s, _ := newService(t)
	ingest(t, s, draft("D1", "R1", 18, 0.97)) // West, 18% -> U01

	if _, err := s.Approve("D1", "U01", ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("manager must not skip the specialist stage, got %v", err)
	}
	q, err := s.Approve("D1", "S01", "")
	if err != nil || q.Status != model.StatusPendingApprover {
		t.Fatalf("after specialist: status=%s err=%v", q.Status, err)
	}
	for _, who := range []string{"U03", "S02", "U05"} { // wrong region, a specialist, someone senior but not routed
		if _, err := s.Approve("D1", who, ""); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s is not the routed approver; got %v", who, err)
		}
	}
	q, err = s.Approve("D1", "U01", "ok")
	if err != nil || q.Status != model.StatusApproved || len(q.Approvals) != 2 {
		t.Fatalf("after approver: status=%s approvals=%d err=%v", q.Status, len(q.Approvals), err)
	}
}

func TestDoubleApprovalIsRefused(t *testing.T) {
	s, _ := newService(t)
	ingest(t, s, draft("D1", "R1", 10, 0.97))
	if _, err := s.Approve("D1", "S01", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve("D1", "S02", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("second approval must conflict, got %v", err)
	}
	if n := len(s.Store.Audit("D1")); n != 2 {
		t.Fatalf("refused action must not be audited as a change; got %d events", n)
	}
}

func TestConcurrentApprovalsOnlyOneWins(t *testing.T) {
	s, _ := newService(t)
	ingest(t, s, draft("D1", "R1", 10, 0.97))
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for _, u := range []string{"S01", "S02", "S01", "S02"} {
		wg.Add(1)
		go func(u string) {
			defer wg.Done()
			if _, err := s.Approve("D1", u, ""); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(u)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("exactly one approval should succeed, got %d", wins)
	}
}

func TestFlaggedQuoteNeedsSpecialistComment(t *testing.T) {
	s, _ := newService(t)
	ingest(t, s, draft("D1", "R1", 10, 0.60)) // low confidence
	if _, err := s.Approve("D1", "S01", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("flagged quote needs a comment, got %v", err)
	}
	if q, err := s.Approve("D1", "S01", "confirmed part with customer by phone"); err != nil || q.Status != model.StatusApproved {
		t.Fatalf("status=%s err=%v", q.Status, err)
	}
}

func TestRejectRequiresReason(t *testing.T) {
	s, _ := newService(t)
	ingest(t, s, draft("D1", "R1", 10, 0.97))
	if _, err := s.Reject("D1", "S01", " "); !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
	q, err := s.Reject("D1", "S01", "customer withdrew RFQ")
	if err != nil || q.Status != model.StatusRejected {
		t.Fatalf("status=%s err=%v", q.Status, err)
	}
}

func TestUnknownUserIsUnauthorized(t *testing.T) {
	s, _ := newService(t)
	ingest(t, s, draft("D1", "R1", 10, 0.97))
	if _, err := s.Approve("D1", "X99", ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("want ErrUnauthorized, got %v", err)
	}
}

func TestDuplicateDraftCreatesNoApprovalRequest(t *testing.T) {
	s, _ := newService(t)
	ingest(t, s, draft("D1", "R1", 18, 0.97))
	d2 := draft("D2", "R1", 18, 0.97)
	d2.CreatedAt = now
	dup := ingest(t, s, d2)
	if dup.Status != model.StatusDuplicate || dup.DuplicateOf != "D1" {
		t.Fatalf("status=%s duplicate_of=%s", dup.Status, dup.DuplicateOf)
	}
	if _, err := s.Approve("D2", "S01", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("a duplicate cannot be approved, got %v", err)
	}
	inbox, _ := s.Inbox("S01")
	if len(inbox) != 1 || inbox[0].DraftID != "D1" {
		t.Fatalf("specialist inbox should only hold D1, got %d", len(inbox))
	}
}

func TestResentDraftIDIsIdempotent(t *testing.T) {
	s, _ := newService(t)
	first := ingest(t, s, draft("D1", "R1", 10, 0.97))
	again, created, err := s.Ingest(context.Background(), draft("D1", "R1", 10, 0.97))
	if err != nil || created || again.ProcessedAt != first.ProcessedAt {
		t.Fatalf("resend must return stored quote: created=%v err=%v", created, err)
	}
	if n := len(s.Store.Audit("D1")); n != 1 {
		t.Fatalf("resend must not add audit events, got %d", n)
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	s, path := newService(t)
	ingest(t, s, draft("D1", "R1", 10, 0.97))
	if _, err := s.Approve("D1", "S01", ""); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	q, ok := reopened.Get("D1")
	if !ok || q.Status != model.StatusApproved || len(reopened.Audit("D1")) != 2 {
		t.Fatalf("persisted state lost: ok=%v status=%s audit=%d", ok, q.Status, len(reopened.Audit("D1")))
	}
}

func TestInvalidDraftRejected(t *testing.T) {
	s, _ := newService(t)
	d := draft("D1", "R1", 120, 0.97)
	if _, _, err := s.Ingest(context.Background(), d); !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid for 120%% discount, got %v", err)
	}
}

func TestEditIsStubbed(t *testing.T) {
	s, _ := newService(t)
	ingest(t, s, draft("D1", "R1", 10, 0.97))
	if err := s.Edit("D1", "S01"); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("want ErrNotImplemented, got %v", err)
	}
}
