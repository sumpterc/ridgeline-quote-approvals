package reporting

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeExport(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	base := map[string]string{
		"export_metadata.json": `{"exported_at": "2026-10-11T02:00:00-05:00"}`,
		"products.csv": "part_number,description,category,unit,list_price,status,replaced_by,primary_warehouse\n" +
			"RL1,\"Bearing, sealed\",Bearings,EA,9.30,active,,DAL\n" +
			"RL2,Old fitting,Hydraulics,EA,10.80,discontinued,RL3,PHX\n",
		"customers.csv": "customer_id,name,region,pricing_tier\nC1,Acme,West,contract\n",
		"contract_prices.csv": "customer_id,part_number,contract_price,valid_from,valid_to\n" +
			"C1,RL1,6.89,2025-01-01,2025-12-31\n" +
			"C1,RL1,7.10,2026-01-01,2026-12-31\n" +
			"C1,RL2,9.00,2025-01-01,2025-12-31\n",
		"approvers.csv": "approver_id,name,role,region,backup_approver_id,out_of_office_from,out_of_office_to\n" +
			"U02,Tom,regional_manager,Central,U04,2026-10-12,2026-10-16\n",
	}
	for k, v := range files {
		base[k] = v
	}
	for name, body := range base {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadParsesExport(t *testing.T) {
	db, err := Load(writeExport(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if p := db.Products["RL1"]; p.ListPriceCents != 930 || p.Description != "Bearing, sealed" {
		t.Fatalf("product parse: %+v", p)
	}
	if p := db.Products["RL2"]; p.Status != "discontinued" || p.ReplacedBy != "RL3" {
		t.Fatalf("discontinued parse: %+v", p)
	}
	if !db.Approvers["U02"].IsOut("2026-10-12") {
		t.Fatal("U02 should be out on 2026-10-12")
	}
	now := time.Date(2026, 10, 12, 9, 30, 0, 0, time.FixedZone("CDT", -5*3600))
	if got := db.ExportAge(now); got != 31*time.Hour+30*time.Minute {
		t.Fatalf("export age = %v", got)
	}
}

func TestContractPriceStates(t *testing.T) {
	db, err := Load(writeExport(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if c, st := db.ContractPrice("C1", "RL1", "2026-10-12"); st != ContractValid || c.PriceCents != 710 {
		t.Fatalf("valid contract should win over expired one: %v %+v", st, c)
	}
	if c, st := db.ContractPrice("C1", "RL2", "2026-10-12"); st != ContractExpired || c.ValidTo != "2025-12-31" {
		t.Fatalf("want expired: %v %+v", st, c)
	}
	if _, st := db.ContractPrice("C1", "RL2", "2025-12-31"); st != ContractValid {
		t.Fatalf("valid_to is inclusive: got %v", st)
	}
	if _, st := db.ContractPrice("C9", "RL1", "2026-10-12"); st != ContractNone {
		t.Fatalf("want none: %v", st)
	}
}

// manyProducts builds a products.csv with n good rows plus extra raw rows.
func manyProducts(n int, extra ...string) string {
	var b strings.Builder
	b.WriteString("part_number,description,category,unit,list_price,status,replaced_by,primary_warehouse\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "RLG%03d,good,Cat,EA,1.00,active,,DAL\n", i)
	}
	for _, e := range extra {
		b.WriteString(e + "\n")
	}
	return b.String()
}

func TestMalformedRowIsQuarantinedNotFatal(t *testing.T) {
	dir := writeExport(t, map[string]string{
		"products.csv": manyProducts(99, "RLBAD,x,y,EA,abc,active,,DAL"),
		"contract_prices.csv": "customer_id,part_number,contract_price,valid_from,valid_to\n" +
			"C1,RLG001,0.90,2026-01-01,2026-12-31\n" +
			"C1,RLG002,0.80,2026-13-01,2026-12-31\n",
	})
	db, err := Load(dir)
	if err != nil {
		t.Fatalf("one bad row in 100 must not fail the load: %v", err)
	}
	if _, ok := db.Products["RLG000"]; !ok {
		t.Fatal("good rows must still load")
	}
	if _, ok := db.Products["RLBAD"]; ok {
		t.Fatal("malformed row must not be loaded")
	}
	if e, ok := db.ProductIssue("RLBAD"); !ok || e.Line != 101 || e.File != "products.csv" {
		t.Fatalf("want product issue at products.csv line 101, got %+v ok=%v", e, ok)
	}
	if _, ok := db.ContractIssue("C1", "RLG002"); !ok {
		t.Fatal("bad contract date should be recorded against C1|RLG002")
	}
	if _, ok := db.ContractIssue("C1", "RLG001"); ok {
		t.Fatal("good contract must not be flagged")
	}
}

func TestOneBadRowInSmallTableIsTolerated(t *testing.T) {
	dir := writeExport(t, map[string]string{
		"approvers.csv": "approver_id,name,role,region,backup_approver_id,out_of_office_from,out_of_office_to\n" +
			"U01,Priya,regional_manager,West,U04,,\n" +
			"U02,Tom,regional_manager,Central,U04,2026-10-xx,2026-10-16\n",
	})
	db, err := Load(dir)
	if err != nil {
		t.Fatalf("one bad approver row must not fail the load: %v", err)
	}
	if _, ok := db.Approvers["U02"]; ok {
		t.Fatal("malformed approver must not be loaded")
	}
	if _, ok := db.BadApprovers["U02"]; !ok {
		t.Fatal("malformed approver must be recorded")
	}
}

func TestManyMalformedRowsStillLoadAndAreAllRecorded(t *testing.T) {
	dir := writeExport(t, map[string]string{
		"products.csv": manyProducts(2, "RLBAD1,x,y,EA,abc,active,,DAL", "RLBAD2,x,y,EA,,active,,DAL", ",x,y,EA,1.00,active,,DAL"),
	})
	db, err := Load(dir)
	if err != nil {
		t.Fatalf("malformed rows must never fail the load: %v", err)
	}
	if len(db.Products) != 2 || len(db.Issues) != 3 {
		t.Fatalf("want 2 good products and 3 issues, got %d and %d", len(db.Products), len(db.Issues))
	}
	if _, ok := db.ProductIssue("RLBAD1"); !ok {
		t.Fatal("RLBAD1 must be recorded")
	}
	if db.Issues[2].Key != "" || db.Issues[2].Line != 6 {
		t.Fatalf("row with unreadable key must still be listed: %+v", db.Issues[2])
	}
}

func TestMissingFileFailsLoad(t *testing.T) {
	dir := writeExport(t, nil)
	if err := os.Remove(filepath.Join(dir, "customers.csv")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil {
		t.Fatal("a missing table is structural and must fail the load")
	}
}
