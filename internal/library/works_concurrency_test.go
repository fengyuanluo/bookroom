package library

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/model"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

// regression: INV-2.2/INV-2.3 — concurrent MoveFile (opposite work locks), MergeWorks, IngestReader,
// and Delete must remain deadlock-free under -race with zero FK violations, orphaned covers, or dangling primary_hash.
func TestMoveFileMergeWorksIngestDeleteConcurrencyAndFK(t *testing.T) {
	svc, st, u1 := openTestLib(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	now := time.Now().UnixMilli()
	const u2 = "u2"
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: u2, Username: "reader2", PasswordHash: "x", CreatedAt: now, UpdatedAt: now,
	}))

	srcDir := t.TempDir()
	// Work 1 (2 files) & Work 2 (2 files) will receive concurrent cross-MoveFile + Split calls.
	ep1 := testutil.WriteEPUB(t, srcDir, "w1.epub", testutil.EPUB{Title: "Alpha One", Author: "Auth One", Cover: true})
	txt1 := testutil.WriteFile(t, srcDir, "w1.txt", []byte("alpha text edition content"))
	ep2 := testutil.WriteEPUB(t, srcDir, "w2.epub", testutil.EPUB{Title: "Beta Two", Author: "Auth Two", Cover: true})
	txt2 := testutil.WriteFile(t, srcDir, "w2.txt", []byte("beta text edition content"))

	// Work 3 & Work 4 for concurrent MergeWorks.
	ep3 := testutil.WriteEPUB(t, srcDir, "w3.epub", testutil.EPUB{Title: "Gamma Three", Author: "Auth Three", Cover: true})
	ep4 := testutil.WriteEPUB(t, srcDir, "w4.epub", testutil.EPUB{Title: "Delta Four", Author: "Auth Four", Cover: true})

	// Work 5 for concurrent Delete.
	ep5 := testutil.WriteEPUB(t, srcDir, "w5.epub", testutil.EPUB{Title: "Delete Five", Author: "Auth Five", Cover: true})

	b1, _, err := svc.IngestFile(ctx, ep1, IngestOptions{AddedBy: u1, Shelf: "S1"})
	require.NoError(t, err)
	w1 := *b1.WorkId
	bt1, _, err := svc.IngestFile(ctx, txt1, IngestOptions{AddedBy: u1, WorkID: w1})
	require.NoError(t, err)

	b2, _, err := svc.IngestFile(ctx, ep2, IngestOptions{AddedBy: u2, Shelf: "S2"})
	require.NoError(t, err)
	w2 := *b2.WorkId
	bt2, _, err := svc.IngestFile(ctx, txt2, IngestOptions{AddedBy: u2, WorkID: w2})
	require.NoError(t, err)

	b3, _, err := svc.IngestFile(ctx, ep3, IngestOptions{AddedBy: u1, Shelf: "S3"})
	require.NoError(t, err)
	b4, _, err := svc.IngestFile(ctx, ep4, IngestOptions{AddedBy: u2, Shelf: "S4"})
	require.NoError(t, err)
	b5, _, err := svc.IngestFile(ctx, ep5, IngestOptions{AddedBy: u1, Shelf: "S5"})
	require.NoError(t, err)

	allowedErr := func(err error) bool {
		if err == nil {
			return true
		}
		if ae, ok := apperr.As(err); ok {
			return ae.Status == http.StatusConflict || ae.Status == http.StatusNotFound || ae.Status == http.StatusBadRequest
		}
		return errors.Is(err, context.Canceled)
	}

	var wg sync.WaitGroup
	// Goroutines 1-4: opposite-order MoveFile(txt1 -> w2) vs MoveFile(txt2 -> w1) + split to nil.
	for i := range 6 {
		wg.Add(1)
		go func(iter int) {
			defer wg.Done()
			switch iter % 3 {
			case 0:
				_, merr := svc.MoveFile(ctx, u1, bt1.Hash, &w2)
				assert.True(t, allowedErr(merr), "unexpected MoveFile err: %v", merr)
				_, merr = svc.MoveFile(ctx, u2, bt2.Hash, &w1)
				assert.True(t, allowedErr(merr), "unexpected MoveFile err: %v", merr)
			case 1:
				_, merr := svc.MoveFile(ctx, u2, bt2.Hash, &w2)
				assert.True(t, allowedErr(merr), "unexpected MoveFile err: %v", merr)
				_, merr = svc.MoveFile(ctx, u1, bt1.Hash, &w1)
				assert.True(t, allowedErr(merr), "unexpected MoveFile err: %v", merr)
			case 2:
				_, merr := svc.MoveFile(ctx, u1, bt1.Hash, nil)
				assert.True(t, allowedErr(merr), "unexpected split err: %v", merr)
			}
		}(i)
	}

	// Goroutines 7-8: concurrent MergeWorks(w3 <- w4) and reverse MergeWorks(w4 <- w3).
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, merr := svc.MergeWorks(ctx, u1, []model.MergeWorksItem{{TargetWorkId: *b3.WorkId, SourceWorkIds: []string{*b4.WorkId}}})
		assert.True(t, allowedErr(merr), "unexpected MergeWorks err: %v", merr)
	}()
	go func() {
		defer wg.Done()
		_, merr := svc.MergeWorks(ctx, u2, []model.MergeWorksItem{{TargetWorkId: *b4.WorkId, SourceWorkIds: []string{*b3.WorkId}}})
		assert.True(t, allowedErr(merr), "unexpected MergeWorks err: %v", merr)
	}()

	// Goroutines 9-10: concurrent IngestReader (new EPUB + re-ingest b1 bytes) and Delete(b5).
	ep1Bytes, err := os.ReadFile(ep1)
	require.NoError(t, err)
	wg.Add(3)
	go func() {
		defer wg.Done()
		f, oerr := os.Open(ep1)
		if assert.NoError(t, oerr) {
			defer f.Close()
			_, _, ierr := svc.IngestReader(ctx, f, fmt.Sprintf("reingest_%d.epub", len(ep1Bytes)), IngestOptions{AddedBy: u1, Shelf: "S1"})
			assert.True(t, allowedErr(ierr), "unexpected re-ingest err: %v", ierr)
		}
	}()
	go func() {
		defer wg.Done()
		epNew := testutil.WriteEPUB(t, srcDir, "new.epub", testutil.EPUB{Title: "Epsilon", Author: "Auth New", Cover: true})
		_, _, ierr := svc.IngestFile(ctx, epNew, IngestOptions{AddedBy: u1, Shelf: "SNew"})
		assert.NoError(t, ierr)
	}()
	go func() {
		defer wg.Done()
		derr := svc.Delete(ctx, b5.Hash)
		assert.True(t, allowedErr(derr), "unexpected Delete err: %v", derr)
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("deadlock or timeout waiting for concurrent work mutations")
	}

	// Verify SQLite PRAGMA foreign_key_check reports zero violations.
	fkRows, err := st.R.QueryContext(ctx, "PRAGMA foreign_key_check")
	require.NoError(t, err)
	defer fkRows.Close()
	assert.False(t, fkRows.Next(), "PRAGMA foreign_key_check must return zero violations")
	require.NoError(t, fkRows.Err())

	// Verify every surviving work has >= 1 library_book, valid primary_hash, valid pinned_hash, and tracks covers.
	wRows, err := st.R.QueryContext(ctx, "SELECT id, primary_hash, pinned_hash, cover_file FROM works")
	require.NoError(t, err)
	defer wRows.Close()
	liveCoverFiles := map[string]bool{}
	workCount := 0
	for wRows.Next() {
		var wid, primary string
		var pinned *string
		var coverFile string
		require.NoError(t, wRows.Scan(&wid, &primary, &pinned, &coverFile))
		workCount++
		files, ferr := st.Q.ListLibraryBooksByWork(ctx, wid)
		require.NoError(t, ferr)
		require.NotEmpty(t, files, "work %s has no library_books", wid)

		var hasPrimary bool
		hasPin := pinned == nil || *pinned == ""
		for _, f := range files {
			if f.Hash == primary {
				hasPrimary = true
			}
			if pinned != nil && *pinned != "" && f.Hash == *pinned {
				hasPin = true
			}
		}
		assert.True(t, hasPrimary, "work %s primary_hash %s missing from library_books", wid, primary)
		assert.True(t, hasPin, "work %s pinned_hash missing from library_books", wid)
		if coverFile != "" {
			liveCoverFiles[filepath.Clean(svc.workCoverPath(coverFile))] = true
		}
	}
	require.NoError(t, wRows.Err())
	assert.Positive(t, workCount)

	// Walk covers/ directory and ensure zero unreferenced orphaned cover files remain.
	err = filepath.WalkDir(svc.coverDir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return werr
		}
		assert.True(t, liveCoverFiles[filepath.Clean(p)], "orphaned cover file remained on disk: %s", p)
		return nil
	})
	require.NoError(t, err)
}
