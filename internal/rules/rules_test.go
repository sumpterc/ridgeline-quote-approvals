package rules

import (
	"errors"
	"testing"
)

const today = "2026-10-12"

// testDirectory mirrors reporting_db/approvers.csv so tests don't depend on
// the (non-redistributed) data pack.
func testDirectory() Directory {
	return Directory{
		"U01": {ID: "U01", Role: "regional_manager", Region: "West", BackupID: "U04"},
		"U02": {ID: "U02", Role: "regional_manager", Region: "Central", BackupID: "U04", OutFrom: "2026-10-12", OutTo: "2026-10-16"},
		"U03": {ID: "U03", Role: "regional_manager", Region: "East", BackupID: "U04"},
		"U04": {ID: "U04", Role: "sales_operations_director", Region: "ALL", BackupID: "U05"},
		"U05": {ID: "U05", Role: "vp_sales", Region: "ALL"},
		"S01": {ID: "S01", Role: "quote_specialist", Region: "ALL", BackupID: "S02"},
	}
}

func mustLoad(t *testing.T) Config {
	t.Helper()
	c, err := Load("../../config/approval_rules.json")
	if err != nil {
		t.Fatalf("load shipped config: %v", err)
	}
	return c
}

func TestRouting(t *testing.T) {
	cfg := mustLoad(t)
	cases := []struct {
		name         string
		discount     float64
		net          float64
		region       string
		wantTier     string
		wantRequired string
		wantApprover string
	}{
		{"specialist only: small discount, small total", 10, 5_000, "West", TierSpecialistOnly, "", ""},
		{"specialist only: exactly 15% is not over", 15.00, 24_999.99, "West", TierSpecialistOnly, "", ""},
		{"regional manager: discount just over 15%", 15.01, 1_000, "West", TierRegionalManager, "U01", "U01"},
		{"regional manager: exactly 25% is not over", 25.00, 1_000, "East", TierRegionalManager, "U03", "U03"},
		{"regional manager: net total at $25,000", 5, 25_000, "East", TierRegionalManager, "U03", "U03"},
		{"executive: discount over 25%", 30, 10_000, "West", TierExecutive, "U05", "U05"},
		{"backup: Central manager out of office goes to backup", 18, 1_000, "Central", TierRegionalManager, "U02", "U04"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := cfg.Route(tc.discount, tc.net, tc.region, testDirectory(), today)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if dec.Tier != tc.wantTier || dec.RequiredApproverID != tc.wantRequired || dec.ApproverID != tc.wantApprover {
				t.Fatalf("got tier=%s required=%s approver=%s, want %s/%s/%s",
					dec.Tier, dec.RequiredApproverID, dec.ApproverID, tc.wantTier, tc.wantRequired, tc.wantApprover)
			}
		})
	}
}

func TestBackupChainSkipsMultipleOutOfOffice(t *testing.T) {
	cfg := mustLoad(t)
	dir := testDirectory()
	u4 := dir["U04"]
	u4.OutFrom, u4.OutTo = "2026-10-10", "2026-10-20"
	dir["U04"] = u4

	dec, err := cfg.Route(18, 1_000, "Central", dir, today)
	if err != nil {
		t.Fatal(err)
	}
	if dec.ApproverID != "U05" || len(dec.SkippedOutOfOffice) != 2 {
		t.Fatalf("want U05 after skipping U02,U04; got %s skipped=%v", dec.ApproverID, dec.SkippedOutOfOffice)
	}
}

func TestBackupNotUsedOutsideOutOfOfficeDates(t *testing.T) {
	cfg := mustLoad(t)
	dec, err := cfg.Route(18, 1_000, "Central", testDirectory(), "2026-10-17")
	if err != nil {
		t.Fatal(err)
	}
	if dec.ApproverID != "U02" {
		t.Fatalf("U02 is back on 2026-10-17; got %s", dec.ApproverID)
	}
}

func TestNoAvailableApproverIsAnErrorNotASilentPass(t *testing.T) {
	cfg := mustLoad(t)
	dir := testDirectory()
	vp := dir["U05"]
	vp.OutFrom = "2026-10-01" // open-ended, no backup
	dir["U05"] = vp

	dec, err := cfg.Route(30, 1_000, "West", dir, today)
	if !errors.Is(err, ErrNoApprover) {
		t.Fatalf("want ErrNoApprover, got %v", err)
	}
	if dec.Tier != TierExecutive || dec.RequiredApproverID != "U05" || dec.ApproverID != "" {
		t.Fatalf("decision should keep tier and required approver: %+v", dec)
	}
}

func TestThresholdsComeFromConfig(t *testing.T) {
	cfg := mustLoad(t)
	cfg.Tiers.SpecialistOnly.MaxDiscountPct = 10
	if tier, _ := cfg.SelectTier(12, 1_000); tier != TierRegionalManager {
		t.Fatalf("with a 10%% specialist limit, 12%% should need a manager; got %s", tier)
	}
}

func TestValidateRejectsInvertedTiers(t *testing.T) {
	cfg := mustLoad(t)
	cfg.Tiers.RegionalManager.MaxDiscountPct = 10
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected validation error when manager limit is below specialist limit")
	}
}
