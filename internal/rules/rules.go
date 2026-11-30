// Package rules implements Ridgeline's quote approval policy as data-driven
// configuration (config/approval_rules.json). It has no I/O beyond loading the
// config file, so every tier and fallback is unit-testable.
package rules

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
)

// Tier names, also used in routing output and audit records.
const (
	TierSpecialistOnly  = "specialist_only"
	TierRegionalManager = "regional_manager"
	TierExecutive       = "executive"
)

// Config is the approval policy. Changing thresholds or roles is a config
// change, not a code change.
type Config struct {
	Version                string  `json:"version"`
	Timezone               string  `json:"timezone"`
	SpecialistRole         string  `json:"specialist_role"`
	LowConfidenceThreshold float64 `json:"low_confidence_threshold"`
	StockMaxAgeHours       float64 `json:"stock_max_age_hours"`
	ReportingMaxAgeHours   float64 `json:"reporting_max_age_hours"`
	DuplicateWindowHours   float64 `json:"duplicate_window_hours"`
	Tiers                  Tiers   `json:"tiers"`
}

type Tiers struct {
	SpecialistOnly  SpecialistOnlyTier  `json:"specialist_only"`
	RegionalManager RegionalManagerTier `json:"regional_manager"`
	Executive       ExecutiveTier       `json:"executive"`
}

// SpecialistOnlyTier: discount <= MaxDiscountPct AND net total < NetTotalBelow.
type SpecialistOnlyTier struct {
	MaxDiscountPct float64 `json:"max_discount_pct"`
	NetTotalBelow  float64 `json:"net_total_below"`
}

// RegionalManagerTier: discount <= MaxDiscountPct (above specialist tier), or
// a large net total. Routed to ApproverRole in the customer's region.
type RegionalManagerTier struct {
	MaxDiscountPct float64 `json:"max_discount_pct"`
	ApproverRole   string  `json:"approver_role"`
}

// ExecutiveTier: anything above the regional manager's discount limit.
type ExecutiveTier struct {
	ApproverRole string `json:"approver_role"`
}

// Load reads and validates a rules config file.
func Load(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read rules config: %w", err)
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return Config{}, fmt.Errorf("parse rules config %s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid rules config %s: %w", path, err)
	}
	return c, nil
}

// Validate rejects configs that would silently mis-route quotes.
func (c Config) Validate() error {
	var errs []error
	if c.Version == "" {
		errs = append(errs, errors.New("version is required"))
	}
	if c.SpecialistRole == "" {
		errs = append(errs, errors.New("specialist_role is required"))
	}
	t := c.Tiers
	if t.SpecialistOnly.MaxDiscountPct < 0 || t.SpecialistOnly.NetTotalBelow <= 0 {
		errs = append(errs, errors.New("specialist_only thresholds must be positive"))
	}
	if t.RegionalManager.MaxDiscountPct <= t.SpecialistOnly.MaxDiscountPct {
		errs = append(errs, errors.New("regional_manager.max_discount_pct must exceed specialist_only.max_discount_pct"))
	}
	if t.RegionalManager.ApproverRole == "" || t.Executive.ApproverRole == "" {
		errs = append(errs, errors.New("approver_role is required for regional_manager and executive tiers"))
	}
	if c.LowConfidenceThreshold <= 0 || c.LowConfidenceThreshold > 1 {
		errs = append(errs, errors.New("low_confidence_threshold must be in (0,1]"))
	}
	if c.StockMaxAgeHours <= 0 || c.ReportingMaxAgeHours <= 0 || c.DuplicateWindowHours <= 0 {
		errs = append(errs, errors.New("age/window hours must be positive"))
	}
	return errors.Join(errs...)
}

// SelectTier applies the policy table. discountPct is the effective discount
// (e.g. 17.5 for 17.5%), already rounded to 2 decimals so the decision matches
// the number shown to approvers.
func (c Config) SelectTier(discountPct, netTotal float64) (tier, reason string) {
	t := c.Tiers
	switch {
	case discountPct > t.RegionalManager.MaxDiscountPct:
		return TierExecutive, fmt.Sprintf("effective discount %.2f%% is over %.2f%%", discountPct, t.RegionalManager.MaxDiscountPct)
	case discountPct > t.SpecialistOnly.MaxDiscountPct:
		return TierRegionalManager, fmt.Sprintf("effective discount %.2f%% is over %.2f%%", discountPct, t.SpecialistOnly.MaxDiscountPct)
	case netTotal >= t.SpecialistOnly.NetTotalBelow:
		return TierRegionalManager, fmt.Sprintf("net total $%.2f is $%.0f or more", netTotal, t.SpecialistOnly.NetTotalBelow)
	default:
		return TierSpecialistOnly, fmt.Sprintf("effective discount %.2f%% and net total $%.2f are within specialist limits", discountPct, netTotal)
	}
}

// Approver is a row from reporting_db/approvers.csv.
type Approver struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	Region   string `json:"region"` // a region name, or "ALL"
	BackupID string `json:"backup_approver_id"`
	OutFrom  string `json:"out_of_office_from"` // YYYY-MM-DD inclusive; empty = in office
	OutTo    string `json:"out_of_office_to"`   // YYYY-MM-DD inclusive; empty = open-ended
}

// IsOut reports whether the approver is out of office on day (YYYY-MM-DD).
func (a Approver) IsOut(day string) bool {
	if a.OutFrom == "" {
		return false
	}
	return day >= a.OutFrom && (a.OutTo == "" || day <= a.OutTo)
}

// Directory is the set of known users keyed by ID.
type Directory map[string]Approver

var ErrNoApprover = errors.New("no available approver")

// FindByRole returns the approver with role for region, preferring an exact
// region match over an "ALL" approver. Ties break by ID for determinism.
func (d Directory) FindByRole(role, region string) (Approver, error) {
	var exact, all []Approver
	for _, a := range d {
		if a.Role != role {
			continue
		}
		switch a.Region {
		case region:
			exact = append(exact, a)
		case "ALL":
			all = append(all, a)
		}
	}
	for _, set := range [][]Approver{exact, all} {
		if len(set) > 0 {
			sort.Slice(set, func(i, j int) bool { return set[i].ID < set[j].ID })
			return set[0], nil
		}
	}
	return Approver{}, fmt.Errorf("%w: no %s for region %q", ErrNoApprover, role, region)
}

// ResolveAvailable follows the backup chain from id until it finds someone in
// office on day. It returns the final ID and the chain of IDs that were skipped.
func (d Directory) ResolveAvailable(id, day string) (string, []string, error) {
	var skipped []string
	seen := map[string]bool{}
	cur := id
	for {
		a, ok := d[cur]
		if !ok {
			return "", skipped, fmt.Errorf("%w: unknown user %q", ErrNoApprover, cur)
		}
		if !a.IsOut(day) {
			return cur, skipped, nil
		}
		seen[cur] = true
		skipped = append(skipped, cur)
		if a.BackupID == "" {
			return "", skipped, fmt.Errorf("%w: %s is out of office and has no backup", ErrNoApprover, cur)
		}
		if seen[a.BackupID] {
			return "", skipped, fmt.Errorf("%w: backup chain from %s loops", ErrNoApprover, id)
		}
		cur = a.BackupID
	}
}

// Decision is the routing outcome for one quote.
type Decision struct {
	Tier               string   `json:"tier"`
	Reason             string   `json:"reason"`
	RequiredApproverID string   `json:"required_approver_id,omitempty"` // policy approver before backups
	ApproverID         string   `json:"approver_id,omitempty"`          // who actually approves (backup applied)
	SkippedOutOfOffice []string `json:"skipped_out_of_office,omitempty"`
}

// Route picks the tier and the approver who signs off after the specialist.
// day is today's date (YYYY-MM-DD) in the policy timezone. On error, the
// returned Decision still carries the tier and required approver (if found)
// so the caller can flag the quote instead of dropping it.
func (c Config) Route(discountPct, netTotal float64, region string, dir Directory, day string) (Decision, error) {
	tier, reason := c.SelectTier(discountPct, netTotal)
	dec := Decision{Tier: tier, Reason: reason}

	var role string
	switch tier {
	case TierSpecialistOnly:
		return dec, nil
	case TierRegionalManager:
		role = c.Tiers.RegionalManager.ApproverRole
	case TierExecutive:
		role = c.Tiers.Executive.ApproverRole
	}

	required, err := dir.FindByRole(role, region)
	if err != nil {
		return dec, err
	}
	dec.RequiredApproverID = required.ID

	final, skipped, err := dir.ResolveAvailable(required.ID, day)
	dec.SkippedOutOfOffice = skipped
	if err != nil {
		return dec, err
	}
	dec.ApproverID = final
	return dec, nil
}
