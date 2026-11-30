// Package model holds the types shared by the engine, store, workflow and API.
package model

import "time"

// --- Input: draft quotes from the extraction team ---

type DraftLine struct {
	Line                 int     `json:"line"`
	PartNumber           string  `json:"part_number"`
	Description          string  `json:"description"`
	Quantity             int     `json:"quantity"`
	Unit                 string  `json:"unit"`
	ExtractionConfidence float64 `json:"extraction_confidence"`
}

type Draft struct {
	DraftID             string      `json:"draft_id"`
	RFQID               string      `json:"rfq_id"`
	CustomerID          string      `json:"customer_id"`
	CreatedAt           time.Time   `json:"created_at"`
	PreparedBy          string      `json:"prepared_by"`
	ProposedDiscountPct float64     `json:"proposed_discount_pct"`
	Lines               []DraftLine `json:"lines"`
	Note                string      `json:"note,omitempty"`
}

type DraftFile struct {
	Drafts []Draft `json:"drafts"`
}

// --- Routing outcome (matches outputs/routing_results.json "status") ---

const (
	RoutingSpecialistOnly   = "specialist_only"
	RoutingApproverRequired = "approver_required"
	RoutingDuplicate        = "duplicate"
)

// --- Workflow status ---

const (
	StatusPendingSpecialist = "pending_specialist" // every quote starts here
	StatusPendingApprover   = "pending_approver"   // specialist done, manager/VP next
	StatusApproved          = "approved"           // ready to send; never sent automatically
	StatusRejected          = "rejected"
	StatusDuplicate         = "duplicate" // no approval request created
)

// Flag is a specialist review item. Line is nil for whole-quote flags.
type Flag struct {
	Line   *int   `json:"line"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

func LineFlag(line int, code, reason string) Flag {
	l := line
	return Flag{Line: &l, Code: code, Reason: reason}
}

func QuoteFlag(code, reason string) Flag { return Flag{Code: code, Reason: reason} }

// Price sources for a line.
const (
	PriceContract        = "contract"
	PriceList            = "list"
	PriceListProvisional = "list_provisional" // contract row unreadable; specialist must confirm
	PriceUnpriced        = "unpriced"         // no usable product row; excluded from totals
	StockOK              = "ok"
	StockOutOfStock      = "out_of_stock"
	StockNotFound        = "not_found"
	StockUnavailable     = "unavailable"
)

type LineStock struct {
	Status     string         `json:"status"`
	OnHand     int            `json:"on_hand"`
	Warehouses map[string]int `json:"warehouses,omitempty"`
	AsOf       *time.Time     `json:"as_of,omitempty"`
	Stale      bool           `json:"stale"`
}

type PricedLine struct {
	DraftLine
	PriceSource    string    `json:"price_source"`
	ListUnitCents  int64     `json:"list_unit_cents"`
	UnitPriceCents int64     `json:"unit_price_cents"` // contract or list, before proposed discount
	ListLineCents  int64     `json:"list_line_cents"`
	NetLineCents   int64     `json:"net_line_cents"`
	Stock          LineStock `json:"stock"`
}

// ApprovalStep records one human decision on a quote.
type ApprovalStep struct {
	Stage   string    `json:"stage"` // specialist | approver
	By      string    `json:"by"`
	Action  string    `json:"action"` // approve | reject
	At      time.Time `json:"at"`
	Comment string    `json:"comment,omitempty"`
}

// Quote is a processed draft: priced, checked, flagged and routed.
type Quote struct {
	DraftID     string    `json:"draft_id"`
	RFQID       string    `json:"rfq_id"`
	CustomerID  string    `json:"customer_id"`
	Customer    string    `json:"customer_name,omitempty"`
	Region      string    `json:"region,omitempty"`
	PreparedBy  string    `json:"prepared_by"`
	ReceivedAt  time.Time `json:"received_at"`
	ProcessedAt time.Time `json:"processed_at"`
	Fingerprint string    `json:"fingerprint"`
	Draft       Draft     `json:"draft"` // original input, kept for reprocessing and audit

	Lines                []PricedLine `json:"lines,omitempty"`
	ListTotalCents       int64        `json:"list_total_cents"`
	NetTotalCents        int64        `json:"net_total_cents"`
	EffectiveDiscountPct float64      `json:"effective_discount_pct"`

	Routing            string   `json:"routing"`
	Tier               string   `json:"tier,omitempty"`
	RoutingReason      string   `json:"routing_reason,omitempty"`
	RequiredApproverID string   `json:"required_approver_id,omitempty"`
	ApproverID         string   `json:"approver_id,omitempty"`
	SkippedOutOfOffice []string `json:"skipped_out_of_office,omitempty"`
	SpecialistID       string   `json:"specialist_id,omitempty"`
	Flags              []Flag   `json:"specialist_review_flags"`
	DuplicateOf        string   `json:"duplicate_of,omitempty"`

	Status           string         `json:"status"`
	Approvals        []ApprovalStep `json:"approvals,omitempty"`
	RulesVersion     string         `json:"rules_version"`
	ReportingAsOf    time.Time      `json:"reporting_exported_at"`
	StockAPIAttempts int            `json:"stock_api_attempts"`
}

// AuditEvent is one append-only audit record.
type AuditEvent struct {
	Seq          int64          `json:"seq"`
	QuoteID      string         `json:"quote_id"`
	Actor        string         `json:"actor"` // user ID, or "system"
	ActorRole    string         `json:"actor_role"`
	Action       string         `json:"action"`
	At           time.Time      `json:"at"`
	StatusBefore string         `json:"status_before"`
	StatusAfter  string         `json:"status_after"`
	Details      map[string]any `json:"details,omitempty"`
}
