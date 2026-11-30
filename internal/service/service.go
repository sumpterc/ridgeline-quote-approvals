// Package service is the quote workflow: ingest drafts, and let a specialist
// and then the routed approver approve or reject. Every action is audited
// with who, what, when, and status before/after.
//
// Workflow:
//
//	pending_specialist --specialist approves--> approved           (specialist_only)
//	pending_specialist --specialist approves--> pending_approver   (approver_required)
//	pending_approver   --routed approver approves--> approved
//	pending_specialist | pending_approver --reject--> rejected
//
// "approved" means ready to send. This service never sends a quote and never
// writes to SAP.
package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/engine"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/model"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/rules"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/store"
)

var (
	ErrUnauthorized   = errors.New("unknown user")
	ErrForbidden      = errors.New("forbidden")
	ErrConflict       = errors.New("conflict")
	ErrInvalid        = errors.New("invalid request")
	ErrNotFound       = store.ErrNotFound
	ErrNotImplemented = errors.New("not implemented")
)

const SystemActor = "system"

type Service struct {
	Engine *engine.Engine
	Store  *store.Store
	Now    func() time.Time

	// ingestMu serialises ingestion so two copies of the same draft arriving
	// together cannot both pass duplicate detection. ~400 RFQs/week makes
	// this cheap; production uses a unique constraint on draft_id and the
	// duplicate fingerprint instead.
	ingestMu sync.Mutex
}

func New(e *engine.Engine, s *store.Store, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{Engine: e, Store: s, Now: now}
}

// User looks up a user from the reporting approvers directory.
func (s *Service) User(id string) (rules.Approver, error) {
	u, ok := s.Engine.DB.Approvers[id]
	if !ok || id == "" {
		return rules.Approver{}, fmt.Errorf("%w: %q", ErrUnauthorized, id)
	}
	return u, nil
}

func (s *Service) isSpecialist(u rules.Approver) bool { return u.Role == s.Engine.Rules.SpecialistRole }

// Ingest processes a draft and stores the quote. Re-sending a draft_id that
// was already received returns the stored quote unchanged (created=false).
func (s *Service) Ingest(ctx context.Context, d model.Draft) (model.Quote, bool, error) {
	if err := validateDraft(d); err != nil {
		return model.Quote{}, false, err
	}
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()

	if q, ok := s.Store.Get(d.DraftID); ok {
		return q, false, nil
	}
	now := s.Now()
	q := s.Engine.Process(ctx, d, s.Store.List(), now)

	codes := make([]string, 0, len(q.Flags))
	for _, f := range q.Flags {
		codes = append(codes, f.Code)
	}
	ev := model.AuditEvent{
		Actor: SystemActor, ActorRole: SystemActor, Action: "draft_routed", At: now,
		StatusBefore: "", StatusAfter: q.Status,
		Details: map[string]any{
			"prepared_by": d.PreparedBy, "routing": q.Routing, "tier": q.Tier, "routing_reason": q.RoutingReason,
			"required_approver_id": q.RequiredApproverID, "approver_id": q.ApproverID,
			"skipped_out_of_office": q.SkippedOutOfOffice, "specialist_id": q.SpecialistID,
			"net_total_cents": q.NetTotalCents, "effective_discount_pct": q.EffectiveDiscountPct,
			"flags": codes, "duplicate_of": q.DuplicateOf, "rules_version": q.RulesVersion,
			"reporting_exported_at": q.ReportingAsOf, "stock_api_attempts": q.StockAPIAttempts,
		},
	}
	return s.Store.Insert(q, ev)
}

func validateDraft(d model.Draft) error {
	var problems []string
	if d.DraftID == "" || d.RFQID == "" || d.CustomerID == "" || d.PreparedBy == "" {
		problems = append(problems, "draft_id, rfq_id, customer_id and prepared_by are required")
	}
	if d.CreatedAt.IsZero() {
		problems = append(problems, "created_at is required")
	}
	if d.ProposedDiscountPct < 0 || d.ProposedDiscountPct >= 100 {
		problems = append(problems, "proposed_discount_pct must be in [0, 100)")
	}
	if len(d.Lines) == 0 {
		problems = append(problems, "at least one line is required")
	}
	seen := map[int]bool{}
	for _, l := range d.Lines {
		if l.Quantity <= 0 || l.PartNumber == "" || seen[l.Line] {
			problems = append(problems, fmt.Sprintf("line %d: needs a part_number, a positive quantity and a unique line number", l.Line))
		}
		seen[l.Line] = true
	}
	if len(problems) > 0 {
		return fmt.Errorf("%w: %s", ErrInvalid, strings.Join(problems, "; "))
	}
	return nil
}

// Approve records an approval by userID at the quote's current stage.
func (s *Service) Approve(id, userID, comment string) (model.Quote, error) {
	return s.decide(id, userID, "approve", comment)
}

// Reject records a rejection; a reason is required.
func (s *Service) Reject(id, userID, reason string) (model.Quote, error) {
	if strings.TrimSpace(reason) == "" {
		return model.Quote{}, fmt.Errorf("%w: a reason is required to reject", ErrInvalid)
	}
	return s.decide(id, userID, "reject", reason)
}

func (s *Service) decide(id, userID, action, comment string) (model.Quote, error) {
	user, err := s.User(userID)
	if err != nil {
		return model.Quote{}, err
	}
	comment = strings.TrimSpace(comment)

	return s.Store.Update(id, func(q *model.Quote) (model.AuditEvent, error) {
		before := q.Status
		var stage, after string

		switch q.Status {
		case model.StatusPendingSpecialist:
			stage = "specialist"
			if !s.isSpecialist(user) {
				return model.AuditEvent{}, fmt.Errorf("%w: %s (%s) cannot act at the specialist stage; a quote specialist reviews every quote first", ErrForbidden, user.ID, user.Role)
			}
			if action == "approve" && len(q.Flags) > 0 && comment == "" {
				return model.AuditEvent{}, fmt.Errorf("%w: quote has %d review flag(s); add a comment saying how they were resolved", ErrInvalid, len(q.Flags))
			}
			switch {
			case action == "reject":
				after = model.StatusRejected
			case q.Routing == model.RoutingSpecialistOnly:
				after = model.StatusApproved
			default:
				after = model.StatusPendingApprover // waits here if no approver is available yet
			}

		case model.StatusPendingApprover:
			stage = "approver"
			if q.ApproverID == "" {
				return model.AuditEvent{}, fmt.Errorf("%w: no approver is assigned yet; the specialist must arrange one", ErrForbidden)
			}
			if user.ID != q.ApproverID {
				return model.AuditEvent{}, fmt.Errorf("%w: only the routed approver %s can act on this quote", ErrForbidden, q.ApproverID)
			}
			for _, a := range q.Approvals {
				if a.By == user.ID {
					return model.AuditEvent{}, fmt.Errorf("%w: the same person cannot sign off both stages", ErrForbidden)
				}
			}
			after = model.StatusApproved
			if action == "reject" {
				after = model.StatusRejected
			}

		default:
			// Already approved, rejected or a duplicate: this is how a second
			// (double) approval is refused.
			return model.AuditEvent{}, fmt.Errorf("%w: quote is %s; nothing to %s", ErrConflict, q.Status, action)
		}

		now := s.Now()
		q.Status = after
		q.Approvals = append(q.Approvals, model.ApprovalStep{Stage: stage, By: user.ID, Action: action, At: now, Comment: comment})
		return model.AuditEvent{
			Actor: user.ID, ActorRole: user.Role, Action: stage + "_" + action, At: now,
			StatusBefore: before, StatusAfter: after,
			Details: map[string]any{"comment": comment, "net_total_cents": q.NetTotalCents,
				"effective_discount_pct": q.EffectiveDiscountPct, "approver_id": q.ApproverID},
		}, nil
	})
}

// Edit is a stub. A production edit would: (1) require a specialist at the
// specialist stage, (2) apply the changed lines/discount to the stored draft,
// (3) re-run Engine.Process so pricing, stock, flags and routing are
// recomputed (a bigger discount can move the quote up a tier), (4) reset the
// status to pending_specialist and clear prior approvals, since approval was
// for different numbers, and (5) audit the edit with before/after values for
// every changed field plus the old and new routing.
func (s *Service) Edit(id, userID string) error {
	if _, err := s.User(userID); err != nil {
		return err
	}
	if _, ok := s.Store.Get(id); !ok {
		return ErrNotFound
	}
	return fmt.Errorf("%w: editing is stubbed; an edit re-runs pricing and routing and returns the quote to pending_specialist", ErrNotImplemented)
}

// Inbox returns the quotes waiting for userID's action.
func (s *Service) Inbox(userID string) ([]model.Quote, error) {
	user, err := s.User(userID)
	if err != nil {
		return nil, err
	}
	var out []model.Quote
	for _, q := range s.Store.List() {
		switch {
		case q.Status == model.StatusPendingSpecialist && s.isSpecialist(user):
			out = append(out, q)
		case q.Status == model.StatusPendingApprover && q.ApproverID == user.ID:
			out = append(out, q)
		}
	}
	return out, nil
}
