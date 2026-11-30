package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/engine"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/model"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/reporting"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/rules"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/service"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/stock"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/store"
)

var now = time.Date(2026, 10, 12, 9, 30, 0, 0, time.FixedZone("CDT", -5*3600))

type okStock struct{}

func (okStock) Lookup(_ context.Context, parts []string) (stock.Result, error) {
	res := stock.Result{Items: map[string]stock.Reading{}, NotFound: map[string]bool{}, Attempts: 1}
	for _, p := range parts {
		res.Items[p] = stock.Reading{PartNumber: p, Warehouses: map[string]int{"DAL": 100}, AsOf: now.Add(-time.Hour)}
	}
	return res, nil
}

func newServer(t *testing.T) (*httptest.Server, *service.Service) {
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
			"U04": {ID: "U04", Role: "sales_operations_director", Region: "ALL", BackupID: "U05"},
			"U05": {ID: "U05", Role: "vp_sales", Region: "ALL"},
			"S01": {ID: "S01", Role: "quote_specialist", Region: "ALL"},
		},
		BadProducts: map[string]reporting.RowError{}, BadContracts: map[string]reporting.RowError{},
		BadCustomers: map[string]reporting.RowError{}, BadApprovers: map[string]reporting.RowError{},
		Issues: []reporting.RowError{{File: "products.csv", Line: 7, Key: "RL9", Err: "bad list_price"}},
	}
	e, err := engine.New(cfg, db, okStock{})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "db.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(e, st, func() time.Time { return now })
	srv := httptest.NewServer(New(svc).Handler())
	t.Cleanup(srv.Close)
	return srv, svc
}

func draftJSON(id string, disc float64) string {
	d := model.Draft{DraftID: id, RFQID: "RFQ-" + id, CustomerID: "CW", CreatedAt: now.Add(-10 * time.Minute), PreparedBy: "S01",
		ProposedDiscountPct: disc, Lines: []model.DraftLine{{Line: 1, PartNumber: "RL1", Quantity: 2, Unit: "EA", ExtractionConfidence: 0.97}}}
	b, _ := json.Marshal(d)
	return string(b)
}

func call(t *testing.T, srv *httptest.Server, method, path, user, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if user != "" {
		req.Header.Set(UserHeader, user)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestIdentityRequired(t *testing.T) {
	srv, _ := newServer(t)
	if code, _ := call(t, srv, "GET", "/quotes", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("no header: got %d", code)
	}
	if code, _ := call(t, srv, "GET", "/quotes", "NOBODY", ""); code != http.StatusUnauthorized {
		t.Fatalf("unknown user: got %d", code)
	}
}

func TestSubmitApproveFlowWithRoleChecks(t *testing.T) {
	srv, _ := newServer(t)

	// Only specialists submit drafts.
	if code, _ := call(t, srv, "POST", "/drafts", "U01", draftJSON("DQ-1", 20)); code != http.StatusForbidden {
		t.Fatalf("manager submit: got %d", code)
	}
	code, q := call(t, srv, "POST", "/drafts", "S01", draftJSON("DQ-1", 20))
	if code != http.StatusCreated || q["routing"] != model.RoutingApproverRequired || q["approver_id"] != "U01" {
		t.Fatalf("submit: %d %v", code, q)
	}
	// Re-sending the same draft is idempotent.
	if code, _ := call(t, srv, "POST", "/drafts", "S01", draftJSON("DQ-1", 20)); code != http.StatusOK {
		t.Fatalf("resend: got %d", code)
	}
	// Malformed body.
	if code, _ := call(t, srv, "POST", "/drafts", "S01", `{"draft_id":`); code != http.StatusBadRequest {
		t.Fatalf("bad json: got %d", code)
	}

	// Manager cannot act before the specialist.
	if code, _ := call(t, srv, "POST", "/quotes/DQ-1/approve", "U01", ""); code != http.StatusForbidden {
		t.Fatalf("manager first: got %d", code)
	}
	// Specialist inbox shows it; manager's does not yet.
	if _, l := call(t, srv, "GET", "/quotes?mine=true", "S01", ""); l["count"].(float64) != 1 {
		t.Fatalf("specialist inbox: %v", l)
	}
	if _, l := call(t, srv, "GET", "/quotes?mine=true", "U01", ""); l["count"].(float64) != 0 {
		t.Fatalf("manager inbox early: %v", l)
	}
	if code, q := call(t, srv, "POST", "/quotes/DQ-1/approve", "S01", `{"comment":"checked"}`); code != http.StatusOK || q["status"] != model.StatusPendingApprover {
		t.Fatalf("specialist approve: %d %v", code, q)
	}
	// Wrong approver, then the routed one, then a double approval.
	if code, _ := call(t, srv, "POST", "/quotes/DQ-1/approve", "U05", ""); code != http.StatusForbidden {
		t.Fatalf("wrong approver: got %d", code)
	}
	if code, q := call(t, srv, "POST", "/quotes/DQ-1/approve", "U01", ""); code != http.StatusOK || q["status"] != model.StatusApproved {
		t.Fatalf("manager approve: %d %v", code, q)
	}
	if code, _ := call(t, srv, "POST", "/quotes/DQ-1/approve", "U01", ""); code != http.StatusConflict {
		t.Fatalf("double approve: got %d", code)
	}

	// Audit trail: routed, specialist approve, approver approve.
	_, a := call(t, srv, "GET", "/quotes/DQ-1/audit", "U05", "")
	events := a["events"].([]any)
	if len(events) != 3 {
		t.Fatalf("audit events: %v", a)
	}
	last := events[2].(map[string]any)
	if last["actor"] != "U01" || last["status_before"] != model.StatusPendingApprover || last["status_after"] != model.StatusApproved {
		t.Fatalf("last audit event: %v", last)
	}
	if _, all := call(t, srv, "GET", "/audit", "S01", ""); all["count"].(float64) != 3 {
		t.Fatalf("all audit: %v", all)
	}
}

func TestRejectNeedsReason(t *testing.T) {
	srv, _ := newServer(t)
	call(t, srv, "POST", "/drafts", "S01", draftJSON("DQ-2", 5))
	if code, _ := call(t, srv, "POST", "/quotes/DQ-2/reject", "S01", ""); code != http.StatusBadRequest {
		t.Fatalf("reject without reason: got %d", code)
	}
	if code, q := call(t, srv, "POST", "/quotes/DQ-2/reject", "S01", `{"comment":"customer withdrew"}`); code != http.StatusOK || q["status"] != model.StatusRejected {
		t.Fatalf("reject: %d %v", code, q)
	}
}

func TestNotFoundAndFilters(t *testing.T) {
	srv, _ := newServer(t)
	call(t, srv, "POST", "/drafts", "S01", draftJSON("DQ-3", 5))
	if code, _ := call(t, srv, "GET", "/quotes/NOPE", "S01", ""); code != http.StatusNotFound {
		t.Fatalf("get missing: %d", code)
	}
	if code, _ := call(t, srv, "GET", "/quotes/NOPE/audit", "S01", ""); code != http.StatusNotFound {
		t.Fatalf("audit missing: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/quotes/NOPE/approve", "S01", ""); code != http.StatusNotFound {
		t.Fatalf("approve missing: %d", code)
	}
	if _, l := call(t, srv, "GET", "/quotes?status=approved", "S01", ""); l["count"].(float64) != 0 {
		t.Fatalf("status filter: %v", l)
	}
	if code, q := call(t, srv, "GET", "/quotes/DQ-3", "U01", ""); code != http.StatusOK || q["draft_id"] != "DQ-3" {
		t.Fatalf("get: %d %v", code, q)
	}
}

func TestEditIsStubbedWithExplanation(t *testing.T) {
	srv, _ := newServer(t)
	call(t, srv, "POST", "/drafts", "S01", draftJSON("DQ-4", 5))
	code, body := call(t, srv, "PATCH", "/quotes/DQ-4", "S01", `{}`)
	if code != http.StatusNotImplemented || body["how_an_edit_would_work"] == nil {
		t.Fatalf("edit: %d %v", code, body)
	}
}

func TestHealthReportsMalformedRows(t *testing.T) {
	srv, _ := newServer(t)
	code, h := call(t, srv, "GET", "/health", "", "")
	rows, _ := h["malformed_export_rows"].([]any)
	if code != http.StatusOK || h["status"] != "degraded" || len(rows) != 1 || h["reporting_stale"] != false {
		t.Fatalf("health: %d %v", code, h)
	}
}
