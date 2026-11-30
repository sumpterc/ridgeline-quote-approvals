// Package engine turns one draft quote into a priced, stock-checked, flagged
// and routed Quote. It never writes anywhere: persistence and audit belong to
// the service layer, and nothing here talks to SAP.
package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/model"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/reporting"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/rules"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/stock"
)

// Flag codes (stable identifiers; reasons are human-readable).
const (
	FlagLowConfidence      = "low_confidence"
	FlagUnknownPart        = "unknown_part"
	FlagProductUnreadable  = "product_row_unreadable"
	FlagContractUnreadable = "contract_row_unreadable"
	FlagContractExpired    = "contract_expired"
	FlagDiscontinued       = "discontinued"
	FlagUnitMismatch       = "unit_mismatch"
	FlagStockUnavailable   = "stock_unavailable"
	FlagStockNotFound      = "stock_not_found"
	FlagOutOfStock         = "out_of_stock"
	FlagStockStale         = "stock_stale"
	FlagReportingStale     = "reporting_stale"
	FlagUnknownCustomer    = "unknown_customer"
	FlagNoApprover         = "no_available_approver"
)

type Engine struct {
	Rules rules.Config
	DB    *reporting.DB
	Stock stock.Source
	Loc   *time.Location // policy timezone, for "today"
}

func New(cfg rules.Config, db *reporting.DB, src stock.Source) (*Engine, error) {
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return nil, fmt.Errorf("rules timezone %q: %w", cfg.Timezone, err)
	}
	return &Engine{Rules: cfg, DB: db, Stock: src, Loc: loc}, nil
}

// Fingerprint identifies "same RFQ, same lines" (policy rule 11). Line order
// and line numbering are ignored; part, quantity and unit must match.
func Fingerprint(d model.Draft) string {
	parts := make([]string, 0, len(d.Lines))
	for _, l := range d.Lines {
		parts = append(parts, fmt.Sprintf("%s|%d|%s", strings.ToUpper(l.PartNumber), l.Quantity, strings.ToUpper(l.Unit)))
	}
	sort.Strings(parts)
	return d.RFQID + "#" + strings.Join(parts, ";")
}

// FindDuplicate returns the earliest non-duplicate prior quote with the same
// fingerprint received within the duplicate window before d.
func (e *Engine) FindDuplicate(d model.Draft, prior []model.Quote) string {
	fp := Fingerprint(d)
	window := time.Duration(e.Rules.DuplicateWindowHours * float64(time.Hour))
	var best *model.Quote
	for i := range prior {
		p := &prior[i]
		if p.DraftID == d.DraftID || p.Routing == model.RoutingDuplicate || p.Fingerprint != fp {
			continue
		}
		age := d.CreatedAt.Sub(p.ReceivedAt)
		if age < 0 || age > window {
			continue
		}
		if best == nil || p.ReceivedAt.Before(best.ReceivedAt) {
			best = p
		}
	}
	if best == nil {
		return ""
	}
	return best.DraftID
}

// Process prices, checks, flags and routes one draft. prior is every quote
// already received (for duplicate detection). It always returns a Quote:
// problems become specialist flags, never dropped drafts.
func (e *Engine) Process(ctx context.Context, d model.Draft, prior []model.Quote, now time.Time) model.Quote {
	today := now.In(e.Loc).Format(time.DateOnly)
	q := model.Quote{
		DraftID: d.DraftID, RFQID: d.RFQID, CustomerID: d.CustomerID, PreparedBy: d.PreparedBy,
		ReceivedAt: d.CreatedAt, ProcessedAt: now, Fingerprint: Fingerprint(d), Draft: d,
		RulesVersion: e.Rules.Version, ReportingAsOf: e.DB.ExportedAt, Flags: []model.Flag{},
	}

	// 1. Duplicates: no pricing, no stock calls, no approval request.
	if orig := e.FindDuplicate(d, prior); orig != "" {
		q.Routing, q.Status, q.DuplicateOf = model.RoutingDuplicate, model.StatusDuplicate, orig
		return q
	}

	var lineFlags, quoteFlags []model.Flag

	// 2. Data freshness and customer.
	if age := e.DB.ExportAge(now); age.Hours() > e.Rules.ReportingMaxAgeHours {
		quoteFlags = append(quoteFlags, model.QuoteFlag(FlagReportingStale,
			fmt.Sprintf("reporting data is %.1fh old (limit %.0fh); confirm prices", age.Hours(), e.Rules.ReportingMaxAgeHours)))
	}
	if cust, ok := e.DB.Customers[d.CustomerID]; ok {
		q.Customer, q.Region = cust.Name, cust.Region
	} else if re, bad := e.DB.CustomerIssue(d.CustomerID); bad {
		quoteFlags = append(quoteFlags, model.QuoteFlag(FlagUnknownCustomer,
			fmt.Sprintf("customer row for %s unreadable in reporting export (%s); region unknown", d.CustomerID, re)))
	} else {
		quoteFlags = append(quoteFlags, model.QuoteFlag(FlagUnknownCustomer,
			fmt.Sprintf("customer %s not found in reporting data; region unknown", d.CustomerID)))
	}

	// 3. Pricing, line by line.
	for _, l := range d.Lines {
		pl, flags := e.priceLine(d, l, today)
		lineFlags = append(lineFlags, flags...)
		q.Lines = append(q.Lines, pl)
		q.ListTotalCents += pl.ListLineCents
		q.NetTotalCents += pl.NetLineCents
	}

	// 4. Stock.
	stockFlags, stockQuoteFlag, attempts := e.checkStock(ctx, q.Lines, now)
	q.StockAPIAttempts = attempts
	lineFlags = append(lineFlags, stockFlags...)
	if stockQuoteFlag != nil {
		quoteFlags = append(quoteFlags, *stockQuoteFlag)
	}

	// 5. Effective discount = 1 - net / list (policy rule 6), rounded so the
	// routing decision matches the number approvers see.
	if q.ListTotalCents > 0 {
		q.EffectiveDiscountPct = round2((1 - float64(q.NetTotalCents)/float64(q.ListTotalCents)) * 100)
	}

	// 6. Routing.
	dec, err := e.Rules.Route(q.EffectiveDiscountPct, float64(q.NetTotalCents)/100, q.Region, e.DB.Approvers, today)
	q.Tier, q.RoutingReason = dec.Tier, dec.Reason
	q.RequiredApproverID, q.ApproverID, q.SkippedOutOfOffice = dec.RequiredApproverID, dec.ApproverID, dec.SkippedOutOfOffice
	if dec.Tier == rules.TierSpecialistOnly {
		q.Routing = model.RoutingSpecialistOnly
	} else {
		q.Routing = model.RoutingApproverRequired
	}
	if err != nil {
		// The quote waits (approver_id stays empty); the specialist arranges
		// an approver manually. It is never auto-approved.
		reason := fmt.Sprintf("%v; quote waits for approval - specialist to arrange an approver manually", err)
		if errors.Is(err, rules.ErrNoApprover) && q.Region == "" {
			reason = "cannot route without customer region; quote waits - specialist to confirm customer and arrange an approver"
		}
		quoteFlags = append(quoteFlags, model.QuoteFlag(FlagNoApprover, reason))
	}

	// 7. Specialist assignment: the preparer, or their backup if out today.
	// Any quote specialist may still pick the quote up.
	if id, _, err := e.DB.Approvers.ResolveAvailable(d.PreparedBy, today); err == nil {
		q.SpecialistID = id
	}

	// Line flags in line order (pricing before stock within a line), then
	// whole-quote flags.
	sort.SliceStable(lineFlags, func(i, j int) bool { return *lineFlags[i].Line < *lineFlags[j].Line })
	q.Flags = append(lineFlags, quoteFlags...)
	q.Status = model.StatusPendingSpecialist
	return q
}

func (e *Engine) priceLine(d model.Draft, l model.DraftLine, today string) (model.PricedLine, []model.Flag) {
	pl := model.PricedLine{DraftLine: l}
	var flags []model.Flag

	if l.ExtractionConfidence < e.Rules.LowConfidenceThreshold {
		flags = append(flags, model.LineFlag(l.Line, FlagLowConfidence,
			fmt.Sprintf("extraction confidence %.2f (below %.2f)", l.ExtractionConfidence, e.Rules.LowConfidenceThreshold)))
	}

	p, ok := e.DB.Products[l.PartNumber]
	if !ok {
		pl.PriceSource = model.PriceUnpriced
		if re, bad := e.DB.ProductIssue(l.PartNumber); bad {
			flags = append(flags, model.LineFlag(l.Line, FlagProductUnreadable,
				fmt.Sprintf("product row for %s unreadable in reporting export (%s); cannot price", l.PartNumber, re)))
		} else {
			flags = append(flags, model.LineFlag(l.Line, FlagUnknownPart,
				fmt.Sprintf("part %s not found in reporting data; cannot price", l.PartNumber)))
		}
		return pl, flags
	}

	if p.Status != "active" {
		msg := fmt.Sprintf("part %s is %s", l.PartNumber, p.Status)
		if p.ReplacedBy != "" {
			msg += fmt.Sprintf("; replaced by %s", p.ReplacedBy)
		}
		flags = append(flags, model.LineFlag(l.Line, FlagDiscontinued, msg))
	}
	if l.Unit != "" && p.Unit != "" && !strings.EqualFold(l.Unit, p.Unit) {
		flags = append(flags, model.LineFlag(l.Line, FlagUnitMismatch,
			fmt.Sprintf("draft unit %s does not match catalogue unit %s", l.Unit, p.Unit)))
	}

	pl.ListUnitCents = p.ListPriceCents
	pl.UnitPriceCents, pl.PriceSource = p.ListPriceCents, model.PriceList

	if re, bad := e.DB.ContractIssue(d.CustomerID, l.PartNumber); bad {
		// Decision: price at list provisionally and make the specialist confirm.
		pl.PriceSource = model.PriceListProvisional
		flags = append(flags, model.LineFlag(l.Line, FlagContractUnreadable,
			fmt.Sprintf("contract price row unreadable in reporting export (%s); priced at list provisionally - confirm price", re)))
	} else {
		c, state := e.DB.ContractPrice(d.CustomerID, l.PartNumber, today)
		switch state {
		case reporting.ContractValid:
			pl.UnitPriceCents, pl.PriceSource = c.PriceCents, model.PriceContract
		case reporting.ContractExpired:
			flags = append(flags, model.LineFlag(l.Line, FlagContractExpired,
				fmt.Sprintf("contract price $%.2f expired %s; list price used", float64(c.PriceCents)/100, c.ValidTo)))
		}
	}

	pl.ListLineCents = int64(l.Quantity) * pl.ListUnitCents
	pl.NetLineCents = int64(math.Round(float64(int64(l.Quantity)*pl.UnitPriceCents) * (1 - d.ProposedDiscountPct/100)))
	return pl, flags
}

// checkStock fills each line's stock info and returns line flags, plus a
// quote-level flag when the API was unavailable after retries.
func (e *Engine) checkStock(ctx context.Context, lines []model.PricedLine, now time.Time) ([]model.Flag, *model.Flag, int) {
	parts := make([]string, 0, len(lines))
	for _, l := range lines {
		parts = append(parts, l.PartNumber)
	}
	res, err := e.Stock.Lookup(ctx, parts)
	if err != nil {
		for i := range lines {
			lines[i].Stock = model.LineStock{Status: model.StockUnavailable}
		}
		f := model.QuoteFlag(FlagStockUnavailable,
			fmt.Sprintf("stock unavailable after retries (%d attempts); confirm availability before sending", res.Attempts))
		return nil, &f, res.Attempts
	}

	maxAge := time.Duration(e.Rules.StockMaxAgeHours * float64(time.Hour))
	var flags []model.Flag
	for i := range lines {
		l := &lines[i]
		r, ok := res.Items[l.PartNumber]
		if !ok {
			l.Stock = model.LineStock{Status: model.StockNotFound}
			flags = append(flags, model.LineFlag(l.Line, FlagStockNotFound,
				fmt.Sprintf("part %s not found in stock API (backorder, substitute or remove)", l.PartNumber)))
			continue
		}
		asOf := r.AsOf
		l.Stock = model.LineStock{OnHand: r.OnHand(), Warehouses: r.Warehouses, AsOf: &asOf, Status: model.StockOK}
		if l.Stock.OnHand == 0 {
			l.Stock.Status = model.StockOutOfStock
			flags = append(flags, model.LineFlag(l.Line, FlagOutOfStock,
				"out of stock in all warehouses (backorder, substitute or remove)"))
		}
		if age := now.Sub(r.AsOf); age > maxAge {
			l.Stock.Stale = true
			flags = append(flags, model.LineFlag(l.Line, FlagStockStale,
				fmt.Sprintf("stock reading is %.0fh old (as of %s, limit %.0fh); confirm availability",
					age.Hours(), r.AsOf.Format(time.RFC3339), e.Rules.StockMaxAgeHours)))
		}
	}
	return flags, nil, res.Attempts
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }
