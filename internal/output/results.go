// Package output writes outputs/routing_results.json in the exact shape the
// challenge brief specifies (Deliverable 1).
package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/model"
)

// Money is USD from integer cents, always written with two decimals
// (1234.50, not 1234.5) while remaining a JSON number.
type Money int64

func (m Money) MarshalJSON() ([]byte, error) {
	sign := ""
	c := int64(m)
	if c < 0 {
		sign, c = "-", -c
	}
	return []byte(fmt.Sprintf("%s%d.%02d", sign, c/100, c%100)), nil
}

// FlagOut is one specialist review flag. Line is null for whole-quote flags.
type FlagOut struct {
	Line   *int   `json:"line"`
	Reason string `json:"reason"`
}

// Result is one object in routing_results.json. Field order matches the brief.
type Result struct {
	DraftID              string    `json:"draft_id"`
	Status               string    `json:"status"`
	NetTotal             *Money    `json:"net_total"`
	EffectiveDiscountPct *float64  `json:"effective_discount_pct"`
	ApproverID           *string   `json:"approver_id"`
	SpecialistReview     []FlagOut `json:"specialist_review_flags"`
	DuplicateOf          *string   `json:"duplicate_of"`
}

// FromQuote maps a processed quote to its routing result.
//
//   - duplicate: net_total, effective_discount_pct and approver_id are null
//     (no pricing and no approval request is created for a duplicate).
//   - specialist_only: approver_id is null (no approver after the specialist).
//   - approver_required with no available approver: approver_id is null and
//     the quote carries a "no available approver" flag; it waits.
func FromQuote(q model.Quote) Result {
	r := Result{
		DraftID:          q.DraftID,
		Status:           q.Routing,
		SpecialistReview: make([]FlagOut, 0, len(q.Flags)),
	}
	for _, f := range q.Flags {
		r.SpecialistReview = append(r.SpecialistReview, FlagOut{Line: f.Line, Reason: f.Reason})
	}
	if q.Routing == model.RoutingDuplicate {
		dup := q.DuplicateOf
		r.DuplicateOf = &dup
		return r
	}
	net := Money(q.NetTotalCents)
	pct := q.EffectiveDiscountPct
	r.NetTotal, r.EffectiveDiscountPct = &net, &pct
	if q.Routing == model.RoutingApproverRequired && q.ApproverID != "" {
		id := q.ApproverID
		r.ApproverID = &id
	}
	return r
}

// Build returns one result per draft, in draft order. Every draft must have a
// processed quote: a missing one is an error, never a silently dropped draft.
func Build(drafts []model.Draft, quotes map[string]model.Quote) ([]Result, error) {
	out := make([]Result, 0, len(drafts))
	for _, d := range drafts {
		q, ok := quotes[d.DraftID]
		if !ok {
			return nil, fmt.Errorf("no processed quote for draft %s", d.DraftID)
		}
		out = append(out, FromQuote(q))
	}
	return out, nil
}

// Write encodes results to path (creating its directory), via a temp file and
// rename so a crash never leaves a half-written file.
func Write(path string, results []Result) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(results); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
