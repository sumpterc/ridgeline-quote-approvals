// Command ridgeline runs the quote approval service.
//
//	ridgeline process [-reset] [-now RFC3339] [-out path]   route the sample drafts, write routing_results.json
//	ridgeline serve   [-now RFC3339]                        start the review/approve HTTP API
//
// Nothing here writes to SAP or to the reporting export; the only files
// written are the quote store and outputs/routing_results.json.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/sumpterc/ridgeline-quote-approvals/internal/api"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/engine"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/model"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/output"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/reporting"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/rules"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/service"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/stock"
	"github.com/sumpterc/ridgeline-quote-approvals/internal/store"
)

// PolicyNow is the "current time" approval_rules.md says to use for the
// sample drafts: Monday, October 12, 2026, 09:30 Central.
const PolicyNow = "2026-10-12T09:30:00-05:00"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "process":
		err = runProcess(os.Args[2:])
	case "serve":
		err = runServe(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		log.Fatalf("ridgeline %s: %v", os.Args[1], err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: ridgeline process [-reset] [-now RFC3339] [-out path]\n       ridgeline serve [-now RFC3339]")
	os.Exit(2)
}

// build wires rules, reporting export, stock client and store into a service.
func build(s Settings, clock func() time.Time) (*service.Service, error) {
	cfg, err := rules.Load(s.RulesPath)
	if err != nil {
		return nil, fmt.Errorf("approval rules: %w", err)
	}
	db, err := reporting.Load(filepath.Join(s.DataDir, "reporting_db"))
	if err != nil {
		return nil, fmt.Errorf("reporting export: %w", err)
	}
	for _, issue := range db.Issues {
		log.Printf("WARNING malformed export row skipped: %s", issue)
	}
	sc := stock.NewClient(s.StockAPIURL)
	sc.AttemptTimeout, sc.MaxAttempts = s.StockTimeout, s.StockMaxAttempts
	sc.BaseBackoff, sc.MaxBackoff = s.StockBackoff, s.StockMaxBackoff
	eng, err := engine.New(cfg, db, sc)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(s.StorePath)
	if err != nil {
		return nil, err
	}
	log.Printf("rules %s | reporting export %s | stock API %s (timeout %s, %d attempts) | store %s",
		cfg.Version, db.ExportedAt.Format(time.RFC3339), s.StockAPIURL, s.StockTimeout, s.StockMaxAttempts, s.StorePath)
	return service.New(eng, st, clock), nil
}

func runProcess(args []string) error {
	fs := flag.NewFlagSet("process", flag.ExitOnError)
	nowFlag := fs.String("now", PolicyNow, "processing time (RFC3339); defaults to the policy's 'now'")
	out := fs.String("out", "outputs/routing_results.json", "where to write routing results")
	reset := fs.Bool("reset", false, "start from an empty quote store (removes the store file first)")
	_ = fs.Parse(args)

	s, err := LoadSettings(nil)
	if err != nil {
		return err
	}
	now, err := time.Parse(time.RFC3339, *nowFlag)
	if err != nil {
		return fmt.Errorf("-now: %w", err)
	}
	if *reset {
		if err := os.Remove(s.StorePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	svc, err := build(s, func() time.Time { return now })
	if err != nil {
		return err
	}

	b, err := os.ReadFile(filepath.Join(s.DataDir, "draft_quotes.json"))
	if err != nil {
		return err
	}
	var df model.DraftFile
	if err := json.Unmarshal(b, &df); err != nil {
		return fmt.Errorf("draft_quotes.json: %w", err)
	}

	// Drafts are ingested in arrival order so duplicate detection sees the
	// original before the copy, whatever order the file lists them in.
	ordered := append([]model.Draft{}, df.Drafts...)
	sortByCreated(ordered)

	ctx := context.Background()
	quotes := map[string]model.Quote{}
	reused := 0
	for _, d := range ordered {
		q, created, err := svc.Ingest(ctx, d)
		if err != nil {
			return fmt.Errorf("draft %s: %w", d.DraftID, err)
		}
		if !created {
			reused++
		}
		quotes[d.DraftID] = q
	}
	if reused > 0 {
		log.Printf("%d draft(s) were already in the store and were not reprocessed (use -reset to start fresh)", reused)
	}

	results, err := output.Build(df.Drafts, quotes)
	if err != nil {
		return err
	}
	if err := output.Write(*out, results); err != nil {
		return err
	}
	printSummary(df.Drafts, quotes)
	log.Printf("wrote %d results to %s", len(results), *out)
	return nil
}

func sortByCreated(ds []model.Draft) {
	for i := 1; i < len(ds); i++ { // stable insertion sort; 10 drafts
		for j := i; j > 0 && ds[j].CreatedAt.Before(ds[j-1].CreatedAt); j-- {
			ds[j], ds[j-1] = ds[j-1], ds[j]
		}
	}
}

func printSummary(drafts []model.Draft, quotes map[string]model.Quote) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "DRAFT\tROUTING\tNET TOTAL\tEFF DISC\tAPPROVER\tFLAGS\tNOTE")
	for _, d := range drafts {
		q := quotes[d.DraftID]
		if q.Routing == model.RoutingDuplicate {
			fmt.Fprintf(tw, "%s\t%s\t-\t-\t-\t%d\tduplicate of %s\n", q.DraftID, q.Routing, len(q.Flags), q.DuplicateOf)
			continue
		}
		approver, note := q.ApproverID, q.Tier
		if approver == "" {
			approver = "-"
		}
		if len(q.SkippedOutOfOffice) > 0 {
			note += fmt.Sprintf(" (%s out -> backup)", strings.Join(q.SkippedOutOfOffice, ","))
		}
		fmt.Fprintf(tw, "%s\t%s\t$%.2f\t%.2f%%\t%s\t%d\t%s\n", q.DraftID, q.Routing,
			float64(q.NetTotalCents)/100, q.EffectiveDiscountPct, approver, len(q.Flags), note)
	}
	tw.Flush()
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	nowFlag := fs.String("now", "", "optional start time (RFC3339) for a simulated clock that then advances in real time, e.g. "+PolicyNow)
	_ = fs.Parse(args)

	s, err := LoadSettings(nil)
	if err != nil {
		return err
	}
	clock := time.Now
	if *nowFlag != "" {
		start, err := time.Parse(time.RFC3339, *nowFlag)
		if err != nil {
			return fmt.Errorf("-now: %w", err)
		}
		began := time.Now()
		clock = func() time.Time { return start.Add(time.Since(began)) }
		log.Printf("simulated clock starting at %s", start.Format(time.RFC3339))
	}
	svc, err := build(s, clock)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              s.Addr,
		Handler:           api.New(svc).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		// Writes include POST /drafts, which waits for stock retries.
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() {
		log.Printf("listening on %s", s.Addr)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Printf("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
