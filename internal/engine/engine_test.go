package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/model"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/reporting"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/rules"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/stock"
)

var (
	cdt = time.FixedZone("CDT", -5*3600)
	now = time.Date(2026, 10, 12, 9, 30, 0, 0, cdt)
)

// fakeStock returns fixed readings, or err for every call.
type fakeStock struct {
	items map[string]stock.Reading
	err   error
}

func (f fakeStock) Lookup(_ context.Context, parts []string) (stock.Result, error) {
	if f.err != nil {
		return stock.Result{Attempts: 4}, f.err
	}
	res := stock.Result{Items: map[string]stock.Reading{}, NotFound: map[string]bool{}, Attempts: 1}
	for _, p := range parts {
		if r, ok := f.items[p]; ok {
			res.Items[p] = r
		} else {
			res.NotFound[p] = true
		}
	}
	return res, nil
}

func reading(part string, qty int, asOf time.Time) stock.Reading {
	return stock.Reading{PartNumber: part, Warehouses: map[string]int{"DAL": qty}, AsOf: asOf}
}

func testDB() *reporting.DB {
	return &reporting.DB{
		ExportedAt: time.Date(2026, 10, 11, 2, 0, 0, 0, cdt),
		Products: map[string]reporting.Product{
			"RL1": {PartNumber: "RL1", Unit: "EA", ListPriceCents: 10000, Status: "active"}, // $100
			"RL2": {PartNumber: "RL2", Unit: "EA", ListPriceCents: 5000, Status: "active"},  // $50
			"RL3": {PartNumber: "RL3", Unit: "BX", ListPriceCents: 2000, Status: "active"},  // $20
		},
		Customers: map[string]reporting.Customer{
			"CW": {ID: "CW", Name: "West Co", Region: "West"},
			"CC": {ID: "CC", Name: "Central Co", Region: "Central"},
		},
		Contracts: map[string][]reporting.Contract{
			"CW|RL2": {{CustomerID: "CW", PartNumber: "RL2", PriceCents: 4000, ValidFrom: "2026-01-01", ValidTo: "2026-12-31"}},
			"CW|RL3": {{CustomerID: "CW", PartNumber: "RL3", PriceCents: 1500, ValidFrom: "2025-01-01", ValidTo: "2025-12-31"}},
		},
		Approvers: rules.Directory{
			"U01": {ID: "U01", Role: "regional_manager", Region: "West", BackupID: "U04"},
			"U02": {ID: "U02", Role: "regional_manager", Region: "Central", BackupID: "U04", OutFrom: "2026-10-12", OutTo: "2026-10-16"},
			"U04": {ID: "U04", Role: "sales_operations_director", Region: "ALL", BackupID: "U05"},
			"U05": {ID: "U05", Role: "vp_sales", Region: "ALL"},
			"S01": {ID: "S01", Role: "quote_specialist", Region: "ALL", BackupID: "S02"},
			"S02": {ID: "S02", Role: "quote_specialist", Region: "ALL"},
		},
		BadProducts: map[string]reporting.RowError{}, BadContracts: map[string]reporting.RowError{},
		BadCustomers: map[string]reporting.RowError{}, BadApprovers: map[string]reporting.RowError{},
	}
}

func goodStock() fakeStock {
	fresh := now.Add(-90 * time.Minute)
	return fakeStock{items: map[string]stock.Reading{
		"RL1": reading("RL1", 500, fresh), "RL2": reading("RL2", 500, fresh), "RL3": reading("RL3", 500, fresh),
	}}
}

func newEngine(t *testing.T, db *reporting.DB, src stock.Source) *Engine {
	t.Helper()
	cfg, err := rules.Load("../../config/approval_rules.json")
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(cfg, db, src)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func draft(id, rfq, cust string, disc float64, created time.Time, lines ...model.DraftLine) model.Draft {
	return model.Draft{DraftID: id, RFQID: rfq, CustomerID: cust, CreatedAt: created, PreparedBy: "S01",
		ProposedDiscountPct: disc, Lines: lines}
}

func line(n int, part string, qty int, conf float64) model.DraftLine {
	unit := "EA"
	if part == "RL3" {
		unit = "BX"
	}
	return model.DraftLine{Line: n, PartNumber: part, Quantity: qty, Unit: unit, ExtractionConfidence: conf}
}

func hasFlag(q model.Quote, code string, lineNo int) bool {
	for _, f := range q.Flags {
		if f.Code != code {
			continue
		}
		if (lineNo == 0 && f.Line == nil) || (f.Line != nil && *f.Line == lineNo) {
			return true
		}
	}
	return false
}

// --- Tiers end to end ---

func TestSpecialistOnlyQuote(t *testing.T) {
	e := newEngine(t, testDB(), goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 10, now, line(1, "RL1", 10, 0.97)), nil, now)
	if q.Routing != model.RoutingSpecialistOnly || q.ApproverID != "" || q.Status != model.StatusPendingSpecialist {
		t.Fatalf("got routing=%s approver=%s status=%s", q.Routing, q.ApproverID, q.Status)
	}
	if q.NetTotalCents != 90000 || q.EffectiveDiscountPct != 10 || len(q.Flags) != 0 {
		t.Fatalf("net=%d eff=%.2f flags=%v", q.NetTotalCents, q.EffectiveDiscountPct, q.Flags)
	}
}

func TestContractPriceCountsTowardEffectiveDiscount(t *testing.T) {
	// RL2 list $50, contract $40 (20% off) + 5% proposed = 24% effective:
	// the proposed 5% alone looks specialist-only, but the quote needs a manager.
	e := newEngine(t, testDB(), goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 5, now, line(1, "RL2", 10, 0.97)), nil, now)
	if q.Lines[0].PriceSource != model.PriceContract || q.NetTotalCents != 38000 {
		t.Fatalf("source=%s net=%d", q.Lines[0].PriceSource, q.NetTotalCents)
	}
	if q.EffectiveDiscountPct != 24 || q.Routing != model.RoutingApproverRequired || q.ApproverID != "U01" {
		t.Fatalf("eff=%.2f routing=%s approver=%s", q.EffectiveDiscountPct, q.Routing, q.ApproverID)
	}
}

func TestLargeOrderNeedsRegionalManager(t *testing.T) {
	e := newEngine(t, testDB(), goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 0, now, line(1, "RL1", 250, 0.97)), nil, now) // $25,000
	if q.Routing != model.RoutingApproverRequired || q.ApproverID != "U01" {
		t.Fatalf("routing=%s approver=%s", q.Routing, q.ApproverID)
	}
}

func TestVPTier(t *testing.T) {
	e := newEngine(t, testDB(), goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 30, now, line(1, "RL1", 1, 0.97)), nil, now)
	if q.Tier != rules.TierExecutive || q.ApproverID != "U05" {
		t.Fatalf("tier=%s approver=%s", q.Tier, q.ApproverID)
	}
}

func TestBackupApproverWhenManagerOut(t *testing.T) {
	e := newEngine(t, testDB(), goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CC", 18, now, line(1, "RL1", 1, 0.97)), nil, now)
	if q.RequiredApproverID != "U02" || q.ApproverID != "U04" || len(q.SkippedOutOfOffice) != 1 {
		t.Fatalf("required=%s approver=%s skipped=%v", q.RequiredApproverID, q.ApproverID, q.SkippedOutOfOffice)
	}
}

func TestNoAvailableApproverWaitsAndFlags(t *testing.T) {
	db := testDB()
	vp := db.Approvers["U05"]
	vp.OutFrom = "2026-10-01"
	db.Approvers["U05"] = vp
	e := newEngine(t, db, goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 30, now, line(1, "RL1", 1, 0.97)), nil, now)
	if q.Routing != model.RoutingApproverRequired || q.ApproverID != "" || q.Status != model.StatusPendingSpecialist {
		t.Fatalf("must wait with no approver: routing=%s approver=%q status=%s", q.Routing, q.ApproverID, q.Status)
	}
	if !hasFlag(q, FlagNoApprover, 0) {
		t.Fatalf("want no-approver flag, got %v", q.Flags)
	}
}

// --- Duplicates ---

func TestDuplicateDetected(t *testing.T) {
	e := newEngine(t, testDB(), goodStock())
	first := e.Process(context.Background(),
		draft("D1", "RFQ-1", "CW", 10, now.Add(-time.Hour), line(1, "RL1", 3, 0.97), line(2, "RL2", 5, 0.97)), nil, now)

	// Same RFQ and lines, different order/numbering, an hour later.
	dup := e.Process(context.Background(),
		draft("D2", "RFQ-1", "CW", 10, now, line(1, "RL2", 5, 0.97), line(2, "RL1", 3, 0.97)), []model.Quote{first}, now)
	if dup.Routing != model.RoutingDuplicate || dup.DuplicateOf != "D1" || dup.Status != model.StatusDuplicate {
		t.Fatalf("want duplicate of D1, got routing=%s dup_of=%s", dup.Routing, dup.DuplicateOf)
	}
	if dup.ApproverID != "" || len(dup.Flags) != 0 {
		t.Fatal("duplicate must not create an approval request")
	}
}

func TestNotDuplicate(t *testing.T) {
	e := newEngine(t, testDB(), goodStock())
	first := e.Process(context.Background(), draft("D1", "RFQ-1", "CW", 10, now.Add(-time.Hour), line(1, "RL1", 3, 0.97)), nil, now)
	cases := map[string]model.Draft{
		"different quantity": draft("D2", "RFQ-1", "CW", 10, now, line(1, "RL1", 4, 0.97)),
		"different RFQ":      draft("D2", "RFQ-2", "CW", 10, now, line(1, "RL1", 3, 0.97)),
		"outside 24h window": draft("D2", "RFQ-1", "CW", 10, now.Add(24*time.Hour), line(1, "RL1", 3, 0.97)),
	}
	for name, d := range cases {
		if q := e.Process(context.Background(), d, []model.Quote{first}, now); q.Routing == model.RoutingDuplicate {
			t.Errorf("%s: should not be a duplicate", name)
		}
	}
}

// --- Specialist review flags ---

func TestLowConfidenceLineIsFlagged(t *testing.T) {
	e := newEngine(t, testDB(), goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 5, now, line(1, "RL1", 1, 0.97), line(2, "RL1", 2, 0.62)), nil, now)
	if !hasFlag(q, FlagLowConfidence, 2) || hasFlag(q, FlagLowConfidence, 1) {
		t.Fatalf("want low-confidence flag on line 2 only: %v", q.Flags)
	}
	if q.Routing != model.RoutingSpecialistOnly {
		t.Fatal("a flag goes to the specialist; it does not change the approval tier")
	}
}

func TestExpiredContractUsesListAndFlags(t *testing.T) {
	e := newEngine(t, testDB(), goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 0, now, line(1, "RL3", 1, 0.97)), nil, now)
	if q.Lines[0].PriceSource != model.PriceList || q.NetTotalCents != 2000 || !hasFlag(q, FlagContractExpired, 1) {
		t.Fatalf("source=%s net=%d flags=%v", q.Lines[0].PriceSource, q.NetTotalCents, q.Flags)
	}
}

func TestUnreadableContractUsesListProvisionally(t *testing.T) {
	db := testDB()
	db.BadContracts["CW|RL2"] = reporting.RowError{File: "contract_prices.csv", Line: 7, Key: "CW|RL2", Err: "bad contract_price"}
	e := newEngine(t, db, goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 0, now, line(1, "RL2", 1, 0.97)), nil, now)
	if q.Lines[0].PriceSource != model.PriceListProvisional || q.NetTotalCents != 5000 {
		t.Fatalf("want list provisional $50, got %s %d", q.Lines[0].PriceSource, q.NetTotalCents)
	}
	if !hasFlag(q, FlagContractUnreadable, 1) {
		t.Fatalf("want contract-unreadable flag: %v", q.Flags)
	}
}

func TestUnreadableProductIsUnpricedAndFlagged(t *testing.T) {
	db := testDB()
	delete(db.Products, "RL2")
	db.BadProducts["RL2"] = reporting.RowError{File: "products.csv", Line: 41, Key: "RL2", Err: `bad list_price "abc"`}
	e := newEngine(t, db, goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 0, now, line(1, "RL1", 1, 0.97), line(2, "RL2", 1, 0.97)), nil, now)
	if q.Lines[1].PriceSource != model.PriceUnpriced || q.NetTotalCents != 10000 {
		t.Fatalf("unreadable line must be excluded from totals: %s %d", q.Lines[1].PriceSource, q.NetTotalCents)
	}
	if !hasFlag(q, FlagProductUnreadable, 2) {
		t.Fatalf("want product-unreadable flag on line 2: %v", q.Flags)
	}
}

func TestStockUnavailableAfterRetriesFlagsQuote(t *testing.T) {
	e := newEngine(t, testDB(), fakeStock{err: stock.ErrUnavailable})
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 5, now, line(1, "RL1", 1, 0.97)), nil, now)
	if !hasFlag(q, FlagStockUnavailable, 0) || q.Lines[0].Stock.Status != model.StockUnavailable {
		t.Fatalf("want quote-level stock-unavailable flag: %v", q.Flags)
	}
	if q.Status != model.StatusPendingSpecialist || q.NetTotalCents == 0 {
		t.Fatal("stock outage must not block pricing or routing")
	}
}

func TestStockNotFoundOutOfStockAndStale(t *testing.T) {
	src := fakeStock{items: map[string]stock.Reading{
		"RL1": reading("RL1", 0, now.Add(-time.Hour)),
		"RL2": reading("RL2", 100, now.Add(-49*time.Hour)),
	}}
	e := newEngine(t, testDB(), src)
	q := e.Process(context.Background(),
		draft("D1", "R1", "CW", 5, now, line(1, "RL1", 1, 0.97), line(2, "RL2", 1, 0.97), line(3, "RL3", 1, 0.97)), nil, now)
	if !hasFlag(q, FlagOutOfStock, 1) || !hasFlag(q, FlagStockStale, 2) || !hasFlag(q, FlagStockNotFound, 3) {
		t.Fatalf("flags: %v", q.Flags)
	}
}

func TestStaleReportingDataFlagsQuote(t *testing.T) {
	db := testDB()
	db.ExportedAt = now.Add(-40 * time.Hour)
	e := newEngine(t, db, goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CW", 5, now, line(1, "RL1", 1, 0.97)), nil, now)
	if !hasFlag(q, FlagReportingStale, 0) {
		t.Fatalf("want reporting-stale flag: %v", q.Flags)
	}
}

func TestUnknownCustomerWaitsForSpecialist(t *testing.T) {
	e := newEngine(t, testDB(), goodStock())
	q := e.Process(context.Background(), draft("D1", "R1", "CX", 18, now, line(1, "RL1", 1, 0.97)), nil, now)
	if !hasFlag(q, FlagUnknownCustomer, 0) || !hasFlag(q, FlagNoApprover, 0) || q.ApproverID != "" {
		t.Fatalf("flags=%v approver=%q", q.Flags, q.ApproverID)
	}
	for _, f := range q.Flags {
		if f.Code == FlagNoApprover && !strings.Contains(f.Reason, "region") {
			t.Fatalf("reason should explain missing region: %s", f.Reason)
		}
	}
}
