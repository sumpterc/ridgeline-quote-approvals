package output

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/model"
)

func TestMoneyAlwaysTwoDecimals(t *testing.T) {
	for cents, want := range map[int64]string{123450: "1234.50", 5: "0.05", 0: "0.00", 4765200: "47652.00", -199: "-1.99"} {
		b, _ := Money(cents).MarshalJSON()
		if string(b) != want {
			t.Errorf("Money(%d) = %s, want %s", cents, b, want)
		}
	}
}

func TestFromQuoteShapes(t *testing.T) {
	approver := FromQuote(model.Quote{
		DraftID: "DQ-1", Routing: model.RoutingApproverRequired, NetTotalCents: 4765200,
		EffectiveDiscountPct: 17.5, ApproverID: "U04",
		Flags: []model.Flag{model.LineFlag(2, "low_confidence", "extraction confidence 0.70"),
			model.QuoteFlag("stock_unavailable", "stock unavailable after retries")},
	})
	specialist := FromQuote(model.Quote{DraftID: "DQ-2", Routing: model.RoutingSpecialistOnly, NetTotalCents: 100, Flags: []model.Flag{}})
	waiting := FromQuote(model.Quote{DraftID: "DQ-3", Routing: model.RoutingApproverRequired, NetTotalCents: 100})
	dup := FromQuote(model.Quote{DraftID: "DQ-4", Routing: model.RoutingDuplicate, DuplicateOf: "DQ-1", NetTotalCents: 999})

	got, _ := json.Marshal([]Result{approver, specialist, waiting, dup})
	want := `[` +
		`{"draft_id":"DQ-1","status":"approver_required","net_total":47652.00,"effective_discount_pct":17.5,"approver_id":"U04","specialist_review_flags":[{"line":2,"reason":"extraction confidence 0.70"},{"line":null,"reason":"stock unavailable after retries"}],"duplicate_of":null},` +
		`{"draft_id":"DQ-2","status":"specialist_only","net_total":1.00,"effective_discount_pct":0,"approver_id":null,"specialist_review_flags":[],"duplicate_of":null},` +
		`{"draft_id":"DQ-3","status":"approver_required","net_total":1.00,"effective_discount_pct":0,"approver_id":null,"specialist_review_flags":[],"duplicate_of":null},` +
		`{"draft_id":"DQ-4","status":"duplicate","net_total":null,"effective_discount_pct":null,"approver_id":null,"specialist_review_flags":[],"duplicate_of":"DQ-1"}` +
		`]`
	if string(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestBuildKeepsDraftOrderAndRejectsMissing(t *testing.T) {
	drafts := []model.Draft{{DraftID: "B"}, {DraftID: "A"}}
	quotes := map[string]model.Quote{
		"A": {DraftID: "A", Routing: model.RoutingSpecialistOnly},
		"B": {DraftID: "B", Routing: model.RoutingSpecialistOnly},
	}
	res, err := Build(drafts, quotes)
	if err != nil || res[0].DraftID != "B" || res[1].DraftID != "A" {
		t.Fatalf("order not preserved: %+v %v", res, err)
	}
	delete(quotes, "A")
	if _, err := Build(drafts, quotes); err == nil || !strings.Contains(err.Error(), "A") {
		t.Fatalf("missing quote must be an error, got %v", err)
	}
}

func TestWriteCreatesDirAndValidJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outputs", "routing_results.json")
	if err := Write(path, []Result{FromQuote(model.Quote{DraftID: "X", Routing: model.RoutingSpecialistOnly})}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var back []map[string]any
	if err := json.Unmarshal(b, &back); err != nil || len(back) != 1 {
		t.Fatalf("invalid output: %v\n%s", err, b)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("temp file left behind")
	}
}
