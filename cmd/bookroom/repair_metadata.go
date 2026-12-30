package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"bookroom/internal/library"
	"bookroom/internal/serial"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

type repairOptions struct {
	dryRun         bool
	cleanMetadata  bool
	compressSerial bool
	vacuum         bool
	requeueScrape  bool
	requeueLimit   int
	requeueStagger time.Duration
}

type scrapeRequeueReport struct {
	PendingBefore int
	PendingAfter  int
	NoMatchBefore int
	NoMatchAfter  int
	EligibleTotal int
	RequeuedCount int
}

type repairMetadataReport struct {
	DryRun   bool
	CleanRan bool
	Clean    library.CleanStockReport
	CompRan  bool
	Compress serial.CompressChaptersReport
	ReqRan   bool
	Requeue  scrapeRequeueReport
}

func (a *app) repairMetadataCmd(ctx context.Context, args []string) error {
	fset := flag.NewFlagSet("repair-metadata", flag.ContinueOnError)
	var opts repairOptions
	fset.BoolVar(&opts.dryRun, "dry-run", false, "preview changes and counts without mutating the database")
	fset.BoolVar(&opts.cleanMetadata, "clean-metadata", false, "fix null/multiline tags and placeholder authors (respecting locked_fields)")
	fset.BoolVar(&opts.compressSerial, "compress-serial-chapters", false, "transparently compress plaintext serial_chapters rows")
	fset.BoolVar(&opts.vacuum, "vacuum", false, "run SQLite VACUUM after compressing serial_chapters")
	fset.BoolVar(&opts.requeueScrape, "requeue-scrape", false, "re-enqueue cleaned-gap, gap serial, and queryable no_match works with staggered next_run_at")
	fset.IntVar(&opts.requeueLimit, "limit", 0, "maximum number of works to re-enqueue for scraping (0 = unlimited)")
	fset.DurationVar(&opts.requeueStagger, "stagger", 2*time.Second, "per-job delay increment for staggered scrape requeue")
	if err := fset.Parse(args); err != nil {
		return err
	}
	if opts.requeueStagger < 0 {
		opts.requeueStagger = 0
	}
	if !opts.cleanMetadata && !opts.compressSerial && !opts.requeueScrape {
		opts.cleanMetadata = true
		opts.compressSerial = true
	}

	ser := serial.New(a.store, a.cfg.DataDir)
	ser.ConfigureBlobStore(a.blobs)
	_, err := runRepairMetadata(ctx, a.store, a.lib, ser, opts, os.Stdout)
	return err
}

func runRepairMetadata(
	ctx context.Context,
	st *store.Store,
	lib *library.Service,
	ser *serial.Service,
	opts repairOptions,
	out io.Writer,
) (repairMetadataReport, error) {
	rep := repairMetadataReport{DryRun: opts.dryRun}
	var cleanedGapIDs []string

	if opts.cleanMetadata {
		rep.CleanRan = true
		cleanRep, err := lib.CleanStockMetadata(ctx, opts.dryRun)
		if err != nil {
			return rep, fmt.Errorf("clean-metadata: %w", err)
		}
		rep.Clean = cleanRep
		cleanedGapIDs = cleanRep.CleanedGapWorkIDs
	}

	if opts.compressSerial {
		rep.CompRan = true
		compRep, err := ser.CompressStockChapters(ctx, opts.dryRun, opts.vacuum)
		if err != nil {
			return rep, fmt.Errorf("compress-serial-chapters: %w", err)
		}
		rep.Compress = compRep
	}

	if opts.requeueScrape {
		rep.ReqRan = true
		reqRep, err := requeueStockScrape(ctx, st, cleanedGapIDs, opts.requeueLimit, opts.requeueStagger, opts.dryRun)
		if err != nil {
			return rep, fmt.Errorf("requeue-scrape: %w", err)
		}
		rep.Requeue = reqRep
	}

	printRepairReport(out, rep)
	return rep, nil
}

func requeueStockScrape(
	ctx context.Context,
	st *store.Store,
	cleanedGapIDs []string,
	limit int,
	stagger time.Duration,
	dryRun bool,
) (scrapeRequeueReport, error) {
	var rep scrapeRequeueReport
	_ = st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM scrape_jobs WHERE status = 'pending'`).Scan(&rep.PendingBefore)
	_ = st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM scrape_jobs WHERE status = 'no_match'`).Scan(&rep.NoMatchBefore)

	seen := make(map[string]bool)
	var candidates []string
	addCandidate := func(workID string) {
		if workID == "" || seen[workID] {
			return
		}
		var curStatus string
		err := st.R.QueryRowContext(ctx, `SELECT status FROM scrape_jobs WHERE work_id = ?`, workID).Scan(&curStatus)
		if err == nil && (curStatus == "pending" || curStatus == "running") {
			return
		}
		seen[workID] = true
		candidates = append(candidates, workID)
	}

	// 1. Works whose metadata was cleaned and now exhibit core metadata gaps.
	for _, id := range cleanedGapIDs {
		w, err := st.Q.GetWork(ctx, id)
		if err == nil && library.HasCoreMetadataGaps(&w) {
			addCandidate(id)
		}
	}

	// 2. Serial works with core metadata gaps.
	serialRows, err := st.R.QueryContext(ctx, `SELECT DISTINCT work_id FROM serial_sources ORDER BY work_id ASC`)
	if err != nil {
		return rep, err
	}
	var serialIDs []string
	for serialRows.Next() {
		var wid string
		if err := serialRows.Scan(&wid); err != nil {
			_ = serialRows.Close()
			return rep, err
		}
		serialIDs = append(serialIDs, wid)
	}
	_ = serialRows.Close()
	for _, wid := range serialIDs {
		w, err := st.Q.GetWork(ctx, wid)
		if err == nil && library.HasCoreMetadataGaps(&w) {
			addCandidate(wid)
		}
	}

	// 3. Previously no_match works that have queryable title/ISBN + core gaps
	// (including former zero-query no_match works without authors).
	noMatchRows, err := st.R.QueryContext(ctx, `SELECT work_id FROM scrape_jobs WHERE status = 'no_match' ORDER BY updated_at ASC, work_id ASC`)
	if err != nil {
		return rep, err
	}
	var noMatchIDs []string
	for noMatchRows.Next() {
		var wid string
		if err := noMatchRows.Scan(&wid); err != nil {
			_ = noMatchRows.Close()
			return rep, err
		}
		noMatchIDs = append(noMatchIDs, wid)
	}
	_ = noMatchRows.Close()
	for _, wid := range noMatchIDs {
		w, err := st.Q.GetWork(ctx, wid)
		if err != nil || !library.HasCoreMetadataGaps(&w) {
			continue
		}
		if w.Isbn != "" || !library.IsPlaceholderTitle(w.Title) {
			addCandidate(wid)
		}
	}

	rep.EligibleTotal = len(candidates)
	if limit > 0 && len(candidates) > limit {
		candidates = candidates[:limit]
	}

	now := time.Now().UnixMilli()
	if !dryRun && len(candidates) > 0 {
		err := st.Tx(ctx, func(q *db.Queries) error {
			for i, wid := range candidates {
				nextRun := now + int64(i)*stagger.Milliseconds()
				if err := q.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
					WorkID:    wid,
					NextRunAt: nextRun,
					UpdatedAt: now,
				}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return rep, err
		}
	}
	rep.RequeuedCount = len(candidates)

	if dryRun {
		rep.PendingAfter = rep.PendingBefore + rep.RequeuedCount
		// Compute projected no_match after.
		noMatchRequeued := 0
		noMatchSet := make(map[string]bool, len(noMatchIDs))
		for _, id := range noMatchIDs {
			noMatchSet[id] = true
		}
		for _, id := range candidates {
			if noMatchSet[id] {
				noMatchRequeued++
			}
		}
		rep.NoMatchAfter = max(0, rep.NoMatchBefore-noMatchRequeued)
	} else {
		_ = st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM scrape_jobs WHERE status = 'pending'`).Scan(&rep.PendingAfter)
		_ = st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM scrape_jobs WHERE status = 'no_match'`).Scan(&rep.NoMatchAfter)
	}
	return rep, nil
}

func printRepairReport(w io.Writer, rep repairMetadataReport) {
	if w == nil {
		return
	}
	mode := "APPLY"
	if rep.DryRun {
		mode = "DRY-RUN"
	}
	fmt.Fprintf(w, "=== bookroom repair-metadata (%s) ===\n", mode)
	if rep.CleanRan {
		c := rep.Clean
		fmt.Fprintf(w, "clean-metadata: works=%d modified=%d locked_skipped=%d\n",
			c.WorksTotal, c.WorksModified, c.LockedFieldsSkipped)
		fmt.Fprintf(w, "  null_tags:           %d -> %d\n", c.NullTagsBefore, c.NullTagsAfter)
		fmt.Fprintf(w, "  dirty_tags:          %d -> %d\n", c.DirtyTagsBefore, c.DirtyTagsAfter)
		fmt.Fprintf(w, "  placeholder_authors: %d -> %d\n", c.PlaceholderAuthorsBefore, c.PlaceholderAuthorsAfter)
		fmt.Fprintf(w, "  core_gap_works:      %d -> %d\n", c.WorksWithCoreGapsBefore, c.WorksWithCoreGapsAfter)
	}
	if rep.CompRan {
		s := rep.Compress
		fmt.Fprintf(w, "compress-serial-chapters: total=%d compressed=%d incompressible=%d vacuum=%v\n",
			s.TotalChapters, s.CompressedChapters, s.SkippedIncompressible, s.VacuumRan)
		fmt.Fprintf(w, "  plaintext_chapters:  %d -> %d\n", s.PlaintextBefore, s.PlaintextAfter)
		fmt.Fprintf(w, "  stored_bytes:        %d -> %d\n", s.RawBytesBefore, s.StoredBytesAfter)
	}
	if rep.ReqRan {
		r := rep.Requeue
		fmt.Fprintf(w, "requeue-scrape: eligible=%d requeued=%d\n", r.EligibleTotal, r.RequeuedCount)
		fmt.Fprintf(w, "  pending_jobs:        %d -> %d\n", r.PendingBefore, r.PendingAfter)
		fmt.Fprintf(w, "  no_match_jobs:       %d -> %d\n", r.NoMatchBefore, r.NoMatchAfter)
	}
}
