package library

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/blobstore"
	"bookroom/internal/model"
	"bookroom/internal/store/db"
)

func TestAuditSrvA_S2_01_ActiveScannerChunkBoundary(t *testing.T) {
	for _, tag := range []string{"title", "style", "textarea"} {
		t.Run(tag, func(t *testing.T) {
			prefix := "<html><head><" + tag + ">"
			closeStart := "</" + tag
			padLen := (32 << 10) - len(prefix) - len(closeStart)
			payload := prefix + strings.Repeat("a", padLen) + closeStart + "><script>alert(1)</script></head></html>"
			active, err := scanActiveStream(context.Background(), strings.NewReader(payload), 1<<20)
			require.NoError(t, err)
			assert.True(t, active, "</%s split across 32 KiB boundary must be caught", tag)
		})
	}
}

func TestAuditSrvA_S2_02_BuildExploreFiltersHidesHiddenShelves(t *testing.T) {
	facets := ExploreFacets{
		Shelves: []model.ShelfNode{
			{Path: "公开", Name: "公开", TotalCount: 2, Hidden: false},
			{Path: "私密", Name: "私密", TotalCount: 1, Hidden: true},
		},
	}
	for _, g := range BuildExploreFilters(facets) {
		if g.Key == "shelf" {
			require.Len(t, g.Options, 1)
			assert.Equal(t, "公开", g.Options[0].Value)
		}
	}
}

func TestAuditSrvA_S2_03_RenameShelfLengthAndLegacyUnhide(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()

	orig := "a/" + strings.Repeat("x", 510) // exactly 512 bytes
	_, _, err := svc.SetShelfVisibility(ctx, uid, orig, true)
	require.NoError(t, err)

	_, err = svc.RenameShelf(ctx, uid, "a", "bb")
	require.Error(t, err, "RenameShelf must reject migrated path > 512 bytes")

	// Legacy over-length entry can still be unhidden cleanly.
	legacyOver := "bb/" + strings.Repeat("x", 510) // 513 bytes
	require.NoError(t, st.WQ.UpsertUserHiddenShelf(ctx, db.UpsertUserHiddenShelfParams{
		UserID: uid, Path: legacyOver, UpdatedAt: time.Now().UnixMilli(),
	}))
	_, paths, err := svc.SetShelfVisibility(ctx, uid, legacyOver, false)
	require.NoError(t, err)
	assert.NotContains(t, paths, legacyOver)
}

func TestAuditSrvA_S2_04_S2_05_MergeCoverModeAndFieldSources(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	hT := testHash("target-s204")
	hS := testHash("src-s204")
	wT, wS := "wk_"+hT, "wk_"+hS
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for _, item := range []struct{ h, w, cov string }{{hT, wT, "legacy.jpg"}, {hS, wS, ""}} {
			if err := q.InsertWork(ctx, db.InsertWorkParams{
				ID: item.w, PrimaryHash: item.h, Title: item.w, Authors: `[]`, Tags: `[]`,
				WorkType: "unknown", CoverFile: item.cov, CoverHash: "",
				LockedFields: `[]`, FieldSources: `{}`, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: item.h, WorkID: item.w, Format: "EPUB", Size: 100,
				FileName: item.h + ".epub", OriginalFilename: item.w + ".epub",
				FilenameMd5: item.h, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
		}
		return q.UpsertBook(ctx, db.UpsertBookParams{
			UserID: uid, BookHash: hT, Format: "EPUB", Title: wT,
			CoverHash: new("deadbeef12345678"), SyncedAt: now,
		})
	}))

	_, err := svc.MergeWorks(ctx, uid, []model.MergeWorksItem{{TargetWorkId: wT, SourceWorkIds: []string{wS}}})
	require.NoError(t, err)
	var ch *string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT cover_hash FROM books WHERE user_id=? AND book_hash=?`, uid, hT).Scan(&ch))
	require.NotNil(t, ch)
	assert.Equal(t, "deadbeef12345678", *ch)

	// S2-05: field_sources preserved & placeholder author skipped.
	dst := &db.Work{Title: "Book", Authors: "[]", FieldSources: `{}`}
	src := &db.Work{Title: "Book", Authors: `["佚名"]`, Description: "Douban desc", FieldSources: `{"description":"scrape:douban:123"}`}
	mergeWorkFieldsFromSource(dst, src)
	assert.Equal(t, "scrape:douban:123", DecodeFieldSources(dst.FieldSources)["description"])
	assert.Equal(t, "[]", dst.Authors)
}

func TestAuditSrvA_S2_06_S2_08_CursorCapAndBoundedQuery(t *testing.T) {
	_, err := decodeCursor(EncodeCursor(MaxListOffset + 1))
	require.Error(t, err)
	c, err := decodeCursor(EncodeCursor(MaxListOffset))
	require.NoError(t, err)
	assert.Equal(t, MaxListOffset, c.Offset)

	assert.Equal(t, "修仙", boundedSearchQuery("修仙"))
	got := boundedSearchQuery("a b c d e f g h i j k")
	assert.LessOrEqual(t, len(strings.Fields(got)), maxSearchTokens)
}

func TestAuditSrvA_S2_07_S3_01_S3_02_S3_05_S3_06_S3_15_HotCacheHardening(t *testing.T) {
	ctx := context.Background()

	// S3-01: bypass when origSize >= maxBytes.
	t.Run("bypass_oversized", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "big.bin")
		payload := bytes.Repeat([]byte("A"), 2048)
		require.NoError(t, os.WriteFile(src, payload, 0o640))
		hc, err := NewHotCache(filepath.Join(dir, "cache"), 1024)
		require.NoError(t, err)
		sp, _, _, cached, err := hc.Resolve(ctx, testHash("big"), src, int64(len(payload)), false)
		require.NoError(t, err)
		assert.False(t, cached)
		assert.Equal(t, src, sp)
	})

	// S3-02: ResolveOpen under 2-slot eviction + Delete has 0 ENOENTs.
	t.Run("resolve_open_eviction_race", func(t *testing.T) {
		dir := t.TempDir()
		payload := bytes.Repeat([]byte("B"), 4096)
		hashes := []string{testHash("o1"), testHash("o2"), testHash("o3")}
		srcs := make([]string, len(hashes))
		for i := range hashes {
			srcs[i] = filepath.Join(dir, fmt.Sprintf("%d.bin", i))
			require.NoError(t, os.WriteFile(srcs[i], payload, 0o640))
		}
		// Budget fits 2 files at once; 3 concurrent files continuously evict each other.
		hc, err := NewHotCache(filepath.Join(dir, "cache"), 2*int64(len(payload))+512)
		require.NoError(t, err)
		var wg sync.WaitGroup
		var errs atomic.Int64
		for i := range 3 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				for range 300 {
					res, oerr := hc.ResolveOpen(ctx, hashes[idx], srcs[idx], int64(len(payload)), false, false)
					if oerr != nil {
						errs.Add(1)
						return
					}
					_ = res.File.Close()
				}
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 300 {
				hc.Delete(hashes[i%3])
			}
		}()
		wg.Wait()
		assert.Zero(t, errs.Load())
	})

	// S3-05: Delete during in-flight populateFromFile does not resurrect.
	t.Run("delete_no_resurrect", func(t *testing.T) {
		dir := t.TempDir()
		fifo := filepath.Join(dir, "slow.fifo")
		require.NoError(t, syscall.Mkfifo(fifo, 0o600))
		hc, err := NewHotCache(filepath.Join(dir, "cache"), 1<<20)
		require.NoError(t, err)
		h := testHash("resurrect-a")
		payload := bytes.Repeat([]byte("R"), 4096)
		done := make(chan error, 1)
		go func() {
			_, _, _, _, rerr := hc.Resolve(ctx, h, fifo, int64(len(payload)), false)
			done <- rerr
		}()
		wf, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		require.NoError(t, err)
		_, _ = wf.Write(payload[:2048])
		time.Sleep(15 * time.Millisecond)
		hc.Delete(h)
		_, _ = wf.Write(payload[2048:])
		_ = wf.Close()
		require.NoError(t, <-done)
		binPath, _ := hc.entryPaths(h)
		_, serr := os.Stat(binPath)
		assert.True(t, errors.Is(serr, os.ErrNotExist))
		assert.Zero(t, hc.TotalBytes())
	})

	// S3-15: scanExisting removes 0-byte .bin, orphan .gz, and corrupt .gz.
	t.Run("scan_existing_hygiene", func(t *testing.T) {
		cacheDir := filepath.Join(t.TempDir(), "cache")
		hZero := testHash("zero-bin")
		hOrphan := testHash("orphan-gz")
		hCorrupt := testHash("corrupt-gz")
		for _, h := range []string{hZero, hOrphan, hCorrupt} {
			require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, h[:2]), 0o750))
		}
		zeroBin := filepath.Join(cacheDir, hZero[:2], hZero+".bin")
		orphanGZ := filepath.Join(cacheDir, hOrphan[:2], hOrphan+".gz")
		corruptBin := filepath.Join(cacheDir, hCorrupt[:2], hCorrupt+".bin")
		corruptGZ := filepath.Join(cacheDir, hCorrupt[:2], hCorrupt+".gz")
		require.NoError(t, os.WriteFile(zeroBin, nil, 0o640))
		require.NoError(t, os.WriteFile(orphanGZ, []byte("orphan"), 0o640))
		require.NoError(t, os.WriteFile(corruptBin, []byte("valid bin payload"), 0o640))
		require.NoError(t, os.WriteFile(corruptGZ, []byte("not-a-gzip"), 0o640))

		hc, err := NewHotCache(cacheDir, 1<<20)
		require.NoError(t, err)
		assert.Equal(t, int64(len("valid bin payload")), hc.TotalBytes())
		_, err = os.Stat(zeroBin)
		assert.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(orphanGZ)
		assert.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(corruptGZ)
		assert.ErrorIs(t, err, os.ErrNotExist)
	})

	// S3-04: concurrent local PutFromFile with unique temp files.
	t.Run("concurrent_copy_file", func(t *testing.T) {
		dir := t.TempDir()
		blobs, err := blobstore.NewLocal(dir)
		require.NoError(t, err)
		dataA := bytes.Repeat([]byte("A"), 128<<10)
		dataB := bytes.Repeat([]byte("B"), 128<<10)
		srcA := filepath.Join(dir, "a.bin")
		srcB := filepath.Join(dir, "b.bin")
		require.NoError(t, os.WriteFile(srcA, dataA, 0o640))
		require.NoError(t, os.WriteFile(srcB, dataB, 0o640))
		const key = "library/ab/abcd/dest.bin"
		dest, ok := blobs.LocalPath(key)
		require.True(t, ok)
		for range 20 {
			_ = os.Remove(dest)
			var wg sync.WaitGroup
			var errs atomic.Int64
			start := make(chan struct{})
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				if _, err := blobs.PutFromFile(ctx, key, srcA, blobstore.PutOptions{}); err != nil {
					errs.Add(1)
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				if _, err := blobs.PutFromFile(ctx, key, srcB, blobstore.PutOptions{}); err != nil {
					errs.Add(1)
				}
			}()
			close(start)
			wg.Wait()
			require.Zero(t, errs.Load())
			got, err := os.ReadFile(dest)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(got, dataA) || bytes.Equal(got, dataB))
		}
	})

	// S2-07: CoverRepresentation follower is not poisoned by canceled leader.
	t.Run("cover_singleflight_no_poison", func(t *testing.T) {
		svc, st, _ := openTestLib(t)
		h := testHash("cover-sf-a")
		wID := "wk_" + h
		covName := h + "-1111222233334444.png"
		covPath := svc.workCoverPath(covName)
		require.NoError(t, os.MkdirAll(filepath.Dir(covPath), 0o750))
		img := image.NewRGBA(image.Rect(0, 0, 800, 800))
		img.Set(0, 0, color.RGBA{R: 100, A: 255})
		var buf bytes.Buffer
		require.NoError(t, png.Encode(&buf, img))
		require.NoError(t, os.WriteFile(covPath, buf.Bytes(), 0o640))
		now := time.Now().UnixMilli()
		require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
			if err := q.InsertWork(ctx, db.InsertWorkParams{
				ID: wID, PrimaryHash: h, Title: "CoverBook", Authors: `[]`, Tags: `[]`,
				WorkType: "unknown", CoverFile: covName, CoverHash: "1111222233334444",
				LockedFields: `[]`, FieldSources: `{}`, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: h, WorkID: wID, Format: "EPUB", Size: 100,
				FileName: h + ".epub", OriginalFilename: "CoverBook.epub",
				FilenameMd5: h, CreatedAt: now, UpdatedAt: now,
			})
		}))

		capSem := cap(thumbDecodeSem)
		for range capSem {
			thumbDecodeSem <- struct{}{}
		}
		leaderCtx, cancelLeader := context.WithCancel(ctx)
		w := 160
		var wg sync.WaitGroup
		var errB error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = svc.CoverRepresentation(leaderCtx, h, &w)
		}()
		time.Sleep(15 * time.Millisecond)
		go func() {
			defer wg.Done()
			_, errB = svc.CoverRepresentation(ctx, h, &w)
		}()
		time.Sleep(15 * time.Millisecond)
		cancelLeader()
		for range capSem {
			<-thumbDecodeSem
		}
		wg.Wait()
		require.NoError(t, errB)
	})
}
