// Package reporting loads Ridgeline's nightly reporting-database export
// (products, customers, contract prices, approvers). It is strictly
// read-only: files are opened for reading and nothing is ever written back.
//
// Production: this would be a read-only connection (or a read replica) to the
// reporting database, refreshed after the 02:00 nightly load, rather than CSVs.
package reporting

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/rules"
)

type Product struct {
	PartNumber       string `json:"part_number"`
	Description      string `json:"description"`
	Category         string `json:"category"`
	Unit             string `json:"unit"`
	ListPriceCents   int64  `json:"list_price_cents"`
	Status           string `json:"status"` // active | discontinued
	ReplacedBy       string `json:"replaced_by,omitempty"`
	PrimaryWarehouse string `json:"primary_warehouse"`
}

type Customer struct {
	ID          string `json:"customer_id"`
	Name        string `json:"name"`
	Region      string `json:"region"`
	PricingTier string `json:"pricing_tier"`
}

type Contract struct {
	CustomerID string `json:"customer_id"`
	PartNumber string `json:"part_number"`
	PriceCents int64  `json:"contract_price_cents"`
	ValidFrom  string `json:"valid_from"` // YYYY-MM-DD inclusive
	ValidTo    string `json:"valid_to"`   // YYYY-MM-DD inclusive
}

// Contract lookup outcomes.
const (
	ContractValid      = "valid"
	ContractExpired    = "expired"
	ContractNotStarted = "not_yet_valid"
	ContractNone       = "none"
)

// DB is an in-memory, read-only snapshot of one nightly export.
type DB struct {
	Products   map[string]Product
	Customers  map[string]Customer
	Contracts  map[string][]Contract // key: customerID + "|" + partNumber
	Approvers  rules.Directory
	ExportedAt time.Time

	// Malformed rows are not loaded. They are kept by key so that only the
	// quotes that depend on them get flagged; every other quote is unaffected.
	BadProducts  map[string]RowError // key: part number
	BadContracts map[string]RowError // key: customerID|partNumber
	BadCustomers map[string]RowError // key: customer ID
	BadApprovers map[string]RowError // key: approver ID
	// Issues lists every malformed row, including ones whose key was unreadable.
	Issues []RowError
}

// RowError describes one malformed row in the export.
type RowError struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Key  string `json:"key,omitempty"`
	Err  string `json:"error"`
}

func (e RowError) String() string {
	return fmt.Sprintf("%s line %d: %s", e.File, e.Line, e.Err)
}

// Load reads every table from dir.
//
// Only structural problems fail the load (missing file, unreadable header,
// bad export metadata): then there is nothing usable to price from.
// Malformed rows never fail the load, however many there are. Each one is
// skipped and recorded in Bad* / Issues, and every quote that depends on it
// is flagged for the quote specialist.
func Load(dir string) (*DB, error) {
	db := &DB{
		Products:     map[string]Product{},
		Customers:    map[string]Customer{},
		Contracts:    map[string][]Contract{},
		Approvers:    rules.Directory{},
		BadProducts:  map[string]RowError{},
		BadContracts: map[string]RowError{},
		BadCustomers: map[string]RowError{},
		BadApprovers: map[string]RowError{},
	}

	var meta struct {
		ExportedAt time.Time `json:"exported_at"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "export_metadata.json"))
	if err != nil {
		return nil, fmt.Errorf("read export metadata: %w", err)
	}
	if err := json.Unmarshal(b, &meta); err != nil || meta.ExportedAt.IsZero() {
		return nil, fmt.Errorf("export_metadata.json: missing or invalid exported_at (%v)", err)
	}
	db.ExportedAt = meta.ExportedAt

	err = db.loadFile(dir, "products.csv", db.BadProducts, func(r row) (string, error) {
		key := r.str("part_number")
		if key == "" {
			return "", errors.New("part_number is empty")
		}
		price, err := r.cents("list_price")
		if err != nil {
			return key, err
		}
		p := Product{
			PartNumber: r.str("part_number"), Description: r.str("description"),
			Category: r.str("category"), Unit: r.str("unit"), ListPriceCents: price,
			Status: r.str("status"), ReplacedBy: r.str("replaced_by"), PrimaryWarehouse: r.str("primary_warehouse"),
		}
		db.Products[p.PartNumber] = p
		return key, nil
	})
	if err != nil {
		return nil, err
	}

	err = db.loadFile(dir, "customers.csv", db.BadCustomers, func(r row) (string, error) {
		c := Customer{ID: r.str("customer_id"), Name: r.str("name"), Region: r.str("region"), PricingTier: r.str("pricing_tier")}
		if c.ID == "" {
			return "", errors.New("customer_id is empty")
		}
		if c.Region == "" {
			return c.ID, errors.New("region is empty")
		}
		db.Customers[c.ID] = c
		return c.ID, nil
	})
	if err != nil {
		return nil, err
	}

	err = db.loadFile(dir, "contract_prices.csv", db.BadContracts, func(r row) (string, error) {
		cust, part := r.str("customer_id"), r.str("part_number")
		if cust == "" || part == "" {
			return "", errors.New("customer_id or part_number is empty")
		}
		k := contractKey(cust, part)
		price, err := r.cents("contract_price")
		if err != nil {
			return k, err
		}
		c := Contract{CustomerID: cust, PartNumber: part, PriceCents: price,
			ValidFrom: r.str("valid_from"), ValidTo: r.str("valid_to")}
		for _, d := range []string{c.ValidFrom, c.ValidTo} {
			if _, err := time.Parse(time.DateOnly, d); err != nil {
				return k, fmt.Errorf("bad contract date %q", d)
			}
		}
		db.Contracts[k] = append(db.Contracts[k], c)
		return k, nil
	})
	if err != nil {
		return nil, err
	}

	err = db.loadFile(dir, "approvers.csv", db.BadApprovers, func(r row) (string, error) {
		a := rules.Approver{ID: r.str("approver_id"), Name: r.str("name"), Role: r.str("role"), Region: r.str("region"),
			BackupID: r.str("backup_approver_id"), OutFrom: r.str("out_of_office_from"), OutTo: r.str("out_of_office_to")}
		if a.ID == "" {
			return "", errors.New("approver_id is empty")
		}
		if a.Role == "" || a.Region == "" {
			return a.ID, errors.New("role or region is empty")
		}
		for _, d := range []string{a.OutFrom, a.OutTo} {
			if d == "" {
				continue
			}
			if _, err := time.Parse(time.DateOnly, d); err != nil {
				return a.ID, fmt.Errorf("bad out-of-office date %q", d)
			}
		}
		db.Approvers[a.ID] = a
		return a.ID, nil
	})
	if err != nil {
		return nil, err
	}
	return db, nil
}

func contractKey(customerID, part string) string { return customerID + "|" + part }

// ContractPrice returns the customer's contract for part on day (YYYY-MM-DD)
// and its state. If several rows exist, a currently valid one wins; otherwise
// the most recently expired one is returned so the caller can flag it.
func (db *DB) ContractPrice(customerID, part, day string) (Contract, string) {
	rows := db.Contracts[contractKey(customerID, part)]
	var valid, expired, future *Contract
	for i := range rows {
		c := &rows[i]
		switch {
		case day < c.ValidFrom:
			future = c
		case day > c.ValidTo:
			if expired == nil || c.ValidTo > expired.ValidTo {
				expired = c
			}
		default:
			if valid == nil || c.ValidFrom > valid.ValidFrom {
				valid = c
			}
		}
	}
	switch {
	case valid != nil:
		return *valid, ContractValid
	case expired != nil:
		return *expired, ContractExpired
	case future != nil:
		return *future, ContractNotStarted
	}
	return Contract{}, ContractNone
}

// ProductIssue reports whether the product row for part was malformed.
func (db *DB) ProductIssue(part string) (RowError, bool) {
	e, ok := db.BadProducts[part]
	return e, ok
}

// ContractIssue reports whether any contract row for customer+part was
// malformed. If so, the price cannot be trusted even if another row loaded:
// the unreadable row might have been the valid one.
func (db *DB) ContractIssue(customerID, part string) (RowError, bool) {
	e, ok := db.BadContracts[contractKey(customerID, part)]
	return e, ok
}

// CustomerIssue reports whether the customer row was malformed.
func (db *DB) CustomerIssue(customerID string) (RowError, bool) {
	e, ok := db.BadCustomers[customerID]
	return e, ok
}

// ExportAge is how old the snapshot is at now.
func (db *DB) ExportAge(now time.Time) time.Duration { return now.Sub(db.ExportedAt) }

// --- CSV helpers ---

type row struct {
	idx  map[string]int
	vals []string
}

func (r row) str(col string) string {
	i, ok := r.idx[col]
	if !ok || i >= len(r.vals) {
		return ""
	}
	return strings.TrimSpace(r.vals[i])
}

// cents parses a dollar amount like "9.53" into integer cents. Money is kept
// in cents everywhere to avoid float drift in totals.
func (r row) cents(col string) (int64, error) {
	s := r.str(col)
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("bad %s %q", col, s)
	}
	return int64(math.Round(f * 100)), nil
}

// loadFile reads one CSV. A malformed row is skipped and recorded in Issues,
// and in bad (keyed) when its key was readable.
func (db *DB) loadFile(dir, name string, bad map[string]RowError, fn func(row) (string, error)) error {
	f, err := os.Open(filepath.Join(dir, name)) // read-only
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	defer f.Close()
	cr := csv.NewReader(f)
	cr.FieldsPerRecord = -1 // a short/long row is a row error, not a file error
	header, err := cr.Read()
	if err != nil {
		return fmt.Errorf("%s: read header: %w", name, err)
	}
	idx := map[string]int{}
	for i, h := range header {
		idx[strings.TrimSpace(h)] = i
	}
	for line := 2; ; line++ {
		vals, err := cr.Read()
		if err == io.EOF {
			break
		}
		var key string
		if err == nil {
			if len(vals) != len(header) {
				err = fmt.Errorf("has %d fields, header has %d", len(vals), len(header))
			} else {
				key, err = fn(row{idx: idx, vals: vals})
			}
		}
		if err != nil {
			re := RowError{File: name, Line: line, Key: key, Err: err.Error()}
			db.Issues = append(db.Issues, re)
			if key != "" {
				bad[key] = re
			}
		}
	}
	return nil
}
