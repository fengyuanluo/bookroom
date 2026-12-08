package library

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func countCoverFilesOnDisk(t *testing.T, coverDir string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(coverDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			assert.NotEqual(t, "wk", filepath.Base(filepath.Dir(path)), "cover must never land in covers/wk/")
			n++
		}
		return nil
	})
	return n
}

func TestFormatPriorityAndCompareFormatPaths(t *testing.T) {
	want := []Format{EPUB, AZW3, MOBI, AZW, FB2, FBZ, CBZ, PDF, TXT, MD, CBR}
	for i := 0; i+1 < len(want); i++ {
		assert.Less(t, CompareFormats(want[i], want[i+1]), 0, "%s must outrank %s", want[i], want[i+1])
	}
	paths := []string{"santi.cbr", "santi.md", "01_santi.txt", "santi.pdf", "santi.azw", "santi.mobi", "santi.azw3", "santi.epub"}
	slices.SortFunc(paths, CompareFormatPaths)
	assert.Equal(t, []string{"santi.epub", "santi.azw3", "santi.mobi", "santi.azw", "santi.pdf", "01_santi.txt", "santi.md", "santi.cbr"}, paths)
}

func TestConservativeAutoGroupingFiveGatesAndZeroOrphanCovers(t *testing.T) {
	svc, _, uid := openTestLib(t)
	ctx := context.Background()
	dir := t.TempDir()

	// 1. TXT ingested first (no cover, no ISBN, bracketed author 【猫腻】), then EPUB with cover & ISBN:
	//    must auto-group into 1 work, promote EPUB to primary, fill ISBN & cover, and leave only 1 cover file.
	txtPath := testutil.WriteFile(t, dir, "《庆余年》【猫腻】.txt", []byte("第一章 风起儋州"))
	bTXT, createdFile, createdWork, err := svc.IngestFileDetailed(ctx, txtPath, IngestOptions{AddedBy: uid, Shelf: "网文"})
	require.NoError(t, err)
	assert.True(t, createdFile)
	assert.True(t, createdWork)
	require.NotNil(t, bTXT.WorkId)
	workID := *bTXT.WorkId
	assert.True(t, IsWorkID(workID))
	assert.Equal(t, 0, countCoverFilesOnDisk(t, svc.coverDir))

	time.Sleep(2 * time.Millisecond)
	epubPath := testutil.WriteEPUB(t, dir, "qingyunian.epub", testutil.EPUB{
		Title: "庆余年", Author: "[中] 猫腻", ISBN: "978-7-0200-7212-5", Description: "完整简介", Cover: true, Salt: "qyn1",
	})
	bEPUB, createdFile, createdWork, err := svc.IngestFileDetailed(ctx, epubPath, IngestOptions{AddedBy: uid, Shelf: "网文"})
	require.NoError(t, err)
	assert.True(t, createdFile)
	assert.False(t, createdWork, "EPUB must attach to existing TXT work")
	assert.Equal(t, workID, *bEPUB.WorkId)
	assert.Equal(t, 1, countCoverFilesOnDisk(t, svc.coverDir))

	// Ingesting a 3rd CBZ with its own embedded cover onto a work that ALREADY has a cover must NOT stage an orphan cover!
	cbzWithCov := testutil.WriteCBZ(t, dir, "qyn_extra.cbz", []string{"p1.png"}, `<ComicInfo><Title>庆余年</Title><Writer>猫腻</Writer></ComicInfo>`)
	bCBZ, _, createdWork3, err := svc.IngestFileDetailed(ctx, cbzWithCov, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	assert.False(t, createdWork3)
	assert.Equal(t, workID, *bCBZ.WorkId)
	assert.Equal(t, 1, countCoverFilesOnDisk(t, svc.coverDir), "rejected embedded cover must never touch disk")

	// Projection invariant ([R1-8]):
	// - GetByHash(txtHash) projects TXT file fields and lb.CreatedAt;
	// - GetWork(workID) & List project EPUB primary file fields and w.CreatedAt;
	// - List(Format: "TXT") projects TXT file fields and w.CreatedAt;
	// - AvailableFormats is NEVER set on primary library books.
	gotTXT, err := svc.GetByHash(ctx, uid, bTXT.Hash)
	require.NoError(t, err)
	assert.Equal(t, bTXT.Hash, gotTXT.Hash)
	assert.Equal(t, model.BookFormatTXT, gotTXT.Format)
	assert.Nil(t, gotTXT.AvailableFormats)
	require.NotNil(t, gotTXT.Files)
	require.Len(t, *gotTXT.Files, 3)
	assert.Equal(t, bEPUB.Hash, (*gotTXT.Files)[0].Hash, "primary EPUB must rank first in files[]")
	assert.True(t, (*gotTXT.Files)[0].IsPrimary)

	gotWork, err := svc.GetWork(ctx, uid, workID)
	require.NoError(t, err)
	assert.Equal(t, bEPUB.Hash, gotWork.Hash, "GetWork must project primary file")
	assert.Equal(t, model.BookFormatEPUB, gotWork.Format)
	require.NotNil(t, gotWork.Isbn)
	assert.Equal(t, "9787020072125", *gotWork.Isbn)
	assert.True(t, gotWork.HasCover)

	txtFiltered, err := svc.List(ctx, uid, ListQuery{Format: "TXT"})
	require.NoError(t, err)
	assert.Equal(t, 1, txtFiltered.Total)
	require.Len(t, txtFiltered.Items, 1)
	assert.Equal(t, bTXT.Hash, txtFiltered.Items[0].Hash, "format=TXT filter must project best TXT file")
	assert.Equal(t, gotWork.AddedAt, txtFiltered.Items[0].AddedAt, "List AddedAt must equal w.CreatedAt")

	// 2. Box-set shared ISBN anti-swallowing guard: Vol 1 & Vol 2 sharing ISBN must NOT merge!
	v1 := testutil.WriteEPUB(t, dir, "pf1.epub", testutil.EPUB{
		Title: "平凡的世界（第一部）", Author: "路遥", ISBN: "978-7-5302-1678-1", Salt: "pf1",
	})
	v2 := testutil.WriteEPUB(t, dir, "pf2.epub", testutil.EPUB{
		Title: "平凡的世界（第二部）", Author: "路遥", ISBN: "978-7-5302-1678-1", Salt: "pf2",
	})
	bv1, _, _, err := svc.IngestFileDetailed(ctx, v1, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	bv2, _, cw2, err := svc.IngestFileDetailed(ctx, v2, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	assert.True(t, cw2, "box-set volumes sharing ISBN must NOT swallow each other")
	assert.NotEqual(t, *bv1.WorkId, *bv2.WorkId)

	// 3. Same-format unilateral series_index & filename volume anti-swallowing ([R1-5]):
	cbz1 := testutil.WriteCBZ(t, dir, "OnePiece_v01.cbz", []string{"p1.png"},
		`<ComicInfo><Title>One Piece</Title><Series>One Piece</Series><Number>1</Number><Writer>尾田荣一郎</Writer></ComicInfo>`)
	cbz2 := testutil.WriteCBZ(t, dir, "OnePiece_v02.cbz", []string{"p2.png"},
		`<ComicInfo><Title>One Piece</Title><Series>One Piece</Series><Number>第2卷</Number><Writer>尾田荣一郎</Writer></ComicInfo>`)
	bc1, _, _, err := svc.IngestFileDetailed(ctx, cbz1, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	bc2, _, cwc2, err := svc.IngestFileDetailed(ctx, cbz2, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	assert.True(t, cwc2, "same-format missing series_index / distinct filename v01 vs v02 must NOT merge")
	assert.NotEqual(t, *bc1.WorkId, *bc2.WorkId)

	// 4. Blacklisted author ("佚名") and different non-empty ISBNs must NOT auto-group:
	anon1 := testutil.WriteFile(t, dir, "《江湖录》佚名.txt", []byte("内容一"))
	anon2 := testutil.WriteEPUB(t, dir, "jianghu.epub", testutil.EPUB{Title: "江湖录", Author: "佚名", Salt: "jh"})
	ba1, _, _, err := svc.IngestFileDetailed(ctx, anon1, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	ba2, _, cwa2, err := svc.IngestFileDetailed(ctx, anon2, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	assert.True(t, cwa2, "blacklisted author 佚名 must never auto-group")
	assert.NotEqual(t, *ba1.WorkId, *ba2.WorkId)

	ed2 := testutil.WriteEPUB(t, dir, "csapp2.epub", testutil.EPUB{Title: "CSAPP", Author: "Bryant", ISBN: "9780136108047", Salt: "e2"})
	ed3 := testutil.WriteEPUB(t, dir, "csapp3.epub", testutil.EPUB{Title: "CSAPP", Author: "Bryant", ISBN: "9780134092669", Salt: "e3"})
	be2, _, _, err := svc.IngestFileDetailed(ctx, ed2, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	be3, _, cwe3, err := svc.IngestFileDetailed(ctx, ed3, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	assert.True(t, cwe3, "different non-empty ISBNs must NOT auto-group on ingest")
	assert.NotEqual(t, *be2.WorkId, *be3.WorkId)

	// 5. Explicit WorkID validation: 404 on nonexistent work, 409 on existing hash belonging to another work,
	//    and 201 when attaching a new file to an explicit work!
	_, _, err = svc.IngestFile(ctx, anon1, IngestOptions{AddedBy: uid, WorkID: "wk_" + strings.Repeat("9", 32)})
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, ae.Status)

	_, _, err = svc.IngestFile(ctx, anon1, IngestOptions{AddedBy: uid, WorkID: *ba2.WorkId})
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, ae.Status)

	explicitMD := testutil.WriteFile(t, dir, "notes.md", []byte("# Extra notes"))
	bMD, createdMD, err := svc.IngestFile(ctx, explicitMD, IngestOptions{AddedBy: uid, WorkID: *ba2.WorkId})
	require.NoError(t, err)
	assert.True(t, createdMD)
	assert.Equal(t, *ba2.WorkId, *bMD.WorkId)
}

func TestSyncWorkStateTxPureReadingClockAndCleanTombstoneBase(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	dir := t.TempDir()

	ep := testutil.WriteEPUB(t, dir, "dune.epub", testutil.EPUB{Title: "Dune", Author: "Frank Herbert", Salt: "ep"})
	tx := testutil.WriteFile(t, dir, "《Dune》Frank Herbert.txt", []byte("Arrakis desert planet"))
	bEPUB, _, err := svc.IngestFile(ctx, ep, IngestOptions{AddedBy: uid, Shelf: "科幻"})
	require.NoError(t, err)
	bTXT, _, err := svc.IngestFile(ctx, tx, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	require.Equal(t, *bEPUB.WorkId, *bTXT.WorkId)
	workID := *bEPUB.WorkId

	// Materialize TXT as well, read EPUB via book_configs at t=2000 ([80, 200]),
	// then bump TXT's books.updated_at at t=5000 via a tag/metadata touch with older config progress at t=1500 ([10, 500]).
	// Pure reading clock ([R1-1]) MUST pick EPUB (readAt=2000 > TXT readAt=1500), NOT TXT's polluted books.updated_at=5000!
	_, err = svc.EnsureUserBook(ctx, uid, bTXT.Hash, "", "reading", true)
	require.NoError(t, err)

	t1500 := int64(1500)
	t2000 := int64(2000)
	t5000 := int64(5000)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.UpsertConfig(ctx, db.UpsertConfigParams{
			UserID: uid, BookHash: bEPUB.Hash, Progress: new("[80,200]"), UpdatedAt: &t2000, CreatedAt: &t2000,
		}); err != nil {
			return err
		}
		if err := q.SetBookProgressIfOlder(ctx, db.SetBookProgressIfOlderParams{
			Progress: new("[80,200]"), UpdatedAt: &t2000, SyncedAt: t2000, UserID: uid, BookHash: bEPUB.Hash,
		}); err != nil {
			return err
		}
		if err := q.UpsertConfig(ctx, db.UpsertConfigParams{
			UserID: uid, BookHash: bTXT.Hash, Progress: new("[10,500]"), UpdatedAt: &t1500, CreatedAt: &t1500,
		}); err != nil {
			return err
		}
		txtBook, err := q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: bTXT.Hash})
		require.NoError(t, err)
		txtBook.Progress = new("[10,500]")
		txtBook.UpdatedAt = &t5000 // polluted by tag edit!
		txtBook.SyncedAt = t5000
		if err := q.UpsertBook(ctx, ToUpsertBookParams(&txtBook)); err != nil {
			return err
		}
		return SyncWorkStateTx(ctx, q, uid, workID, t5000)
	}))

	got, err := svc.GetWork(ctx, uid, workID)
	require.NoError(t, err)
	require.NotNil(t, got.State.LastReadHash)
	assert.Equal(t, bEPUB.Hash, *got.State.LastReadHash, "pure reading clock must beat polluted books.updated_at")
	require.NotNil(t, got.State.Progress)
	assert.Equal(t, []float64{80, 200}, *got.State.Progress)
	require.NotNil(t, got.State.LastReadAt)
	assert.Equal(t, time.UnixMilli(t2000).UTC(), *got.State.LastReadAt)

	// Verify 100% source identity between BookFile.{Progress, LastReadAt} and Book.State!
	require.NotNil(t, got.Files)
	for _, f := range *got.Files {
		switch f.Hash {
		case bEPUB.Hash:
			require.NotNil(t, f.Progress)
			assert.Equal(t, []float64{80, 200}, *f.Progress)
			assert.Equal(t, got.State.LastReadAt, f.LastReadAt)
		case bTXT.Hash:
			require.NotNil(t, f.Progress)
			assert.Equal(t, []float64{10, 500}, *f.Progress)
			require.NotNil(t, f.LastReadAt)
			assert.Equal(t, time.UnixMilli(t1500).UTC(), *f.LastReadAt)
		}
	}

	// Verify CleanSyncBaseRow ([R1-2]) wipes tombstoned Trash shelf while injecting current work shelf "科幻".
	wRow, err := st.Q.GetWork(ctx, workID)
	require.NoError(t, err)
	lbTXT, err := st.Q.GetLibraryBook(ctx, bTXT.Hash)
	require.NoError(t, err)
	uws, err := st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: uid, WorkID: workID})
	require.NoError(t, err)
	tTrash := int64(9999999)
	tomb := db.Book{
		UserID: uid, BookHash: bTXT.Hash, GroupID: new(GroupID("废纸篓")), GroupName: new("废纸篓"),
		GroupUpdatedAt: &tTrash, ReadingStatus: new("abandoned"), ReadingStatusUpdatedAt: &tTrash,
		Progress: new("[10,500]"), SourceTitle: new("OrigSource"), DeletedAt: &tTrash, UpdatedAt: &tTrash,
	}
	cleanBase := CleanSyncBaseRow(&wRow, &lbTXT, &tomb, &uws, uid, tTrash+10)
	require.NotNil(t, cleanBase.GroupName)
	assert.Equal(t, "科幻", *cleanBase.GroupName, "stale pre-delete Trash shelf must be wiped in favor of current uws")
	require.NotNil(t, cleanBase.ReadingStatus)
	assert.Equal(t, "reading", *cleanBase.ReadingStatus)
	require.NotNil(t, cleanBase.Progress)
	assert.Equal(t, "[10,500]", *cleanBase.Progress, "file-specific progress is preserved")

	// Work-scoped counts: 1 work with 2 live Readest `books` rows MUST count as 1 in Shelves, ExploreFacets, List, and RenameShelf!
	shelves, err := svc.Shelves(ctx, uid)
	require.NoError(t, err)
	require.Len(t, shelves, 1)
	assert.Equal(t, 1, shelves[0].Count, "2 live format rows of 1 work must count as 1 work on shelf")

	facets, err := svc.ExploreFacets(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, 1, facets.Statuses["reading"], "2 live format rows of 1 work must count as 1 work in status facet")

	moved, err := svc.RenameShelf(ctx, uid, "科幻", "经典科幻")
	require.NoError(t, err)
	assert.Equal(t, 1, moved, "RenameShelf must report 1 moved work, not 2 files")

	// [R2-1]: Clearing shelf via EPUB hash when ONLY TXT hash is materialized must clear TXT!
	// First tombstone EPUB row as if user swiped-deleted EPUB in Readest while keeping TXT.
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		eb, err := q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: bEPUB.Hash})
		require.NoError(t, err)
		delT := time.Now().UnixMilli() + 100
		eb.DeletedAt = &delT
		eb.UpdatedAt = &delT
		eb.SyncedAt = delT
		if err := q.UpsertBook(ctx, ToUpsertBookParams(&eb)); err != nil {
			return err
		}
		return SyncWorkStateTx(ctx, q, uid, workID, delT)
	}))
	// Now call SetState(bEPUB.Hash, shelf=nil, shelfSet=true): must NOT early-return on tombstoned EPUB!
	cleared, err := svc.SetState(ctx, uid, bEPUB.Hash, nil, true, nil, false)
	require.NoError(t, err)
	assert.Nil(t, cleared.State.Shelf, "clearing state via unmaterialized/tombstoned primary hash must clear live sibling TXT")
	txtAfter, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: bTXT.Hash})
	require.NoError(t, err)
	assert.Nil(t, txtAfter.GroupName)
}

func TestPropagateWorkMetadataIsolatesPageCountAndIncludesAdminSibling(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	dir := t.TempDir()

	cbz := testutil.WriteCBZ(t, dir, "comic.cbz", []string{"p1.png", "p2.png", "p3.png"},
		`<ComicInfo><Title>ComicWork</Title><Writer>ArtistA</Writer></ComicInfo>`)
	txt := testutil.WriteFile(t, dir, "《ComicWork》ArtistA.txt", []byte("小说设定集文本"))

	bCBZ, _, err := svc.IngestFile(ctx, cbz, IngestOptions{AddedBy: uid, Shelf: "漫画"})
	require.NoError(t, err)
	bTXT, _, err := svc.IngestFile(ctx, txt, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	_, err = svc.EnsureUserBook(ctx, uid, bTXT.Hash, "", "", true)
	require.NoError(t, err)

	// Admin edits CBZ in Readest ([R1-3]): admin's own TXT row MUST receive new Title/Author/SyncedAt,
	// and TXT's nil PageCount MUST NOT be polluted by CBZ's PageCount (3)!
	editNow := time.Now().UnixMilli() + 500
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		return ApplyReadestEdit(ctx, q, bCBZ.Hash, uid, ReadestEdit{
			Title:    "ComicWork Renamed",
			Author:   "ArtistA",
			Metadata: json.RawMessage(`{"publisher":"Jump"}`),
		}, editNow)
	}))

	txtRow, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: bTXT.Hash})
	require.NoError(t, err)
	assert.Equal(t, "ComicWork Renamed", txtRow.Title, "admin's own sibling TXT row must receive Readest metadata edit")
	assert.Equal(t, editNow, txtRow.SyncedAt)
	assert.Nil(t, txtRow.PageCount, "PropagateWorkMetadata must NEVER copy file-level page_count onto TXT")

	// SetCover & DeleteCover ([R1-3] tri-state cover_mode = 1 / -1):
	covBytes := append(testutil.PNG(t), []byte("custom-cover")...)
	withCov, err := svc.SetCover(ctx, uid, bTXT.Hash, covBytes)
	require.NoError(t, err)
	assert.True(t, withCov.HasCover)
	assert.Contains(t, withCov.LockedFields, string(model.MetadataFieldCover))
	cf, _, err := svc.CoverFile(ctx, bCBZ.Hash)
	require.NoError(t, err)
	_, statErr := os.Stat(cf.Path)
	require.NoError(t, statErr)

	txtRowCov, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: bTXT.Hash})
	require.NoError(t, err)
	require.NotNil(t, txtRowCov.CoverHash)

	noCov, err := svc.DeleteCover(ctx, uid, bCBZ.Hash)
	require.NoError(t, err)
	assert.False(t, noCov.HasCover)
	assert.Contains(t, noCov.LockedFields, string(model.MetadataFieldCover))
	_, statAfterDel := os.Stat(cf.Path)
	assert.True(t, os.IsNotExist(statAfterDel), "DeleteCover must remove cover file after Tx commit")

	txtRowNoCov, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: bTXT.Hash})
	require.NoError(t, err)
	assert.Nil(t, txtRowNoCov.CoverHash, "DeleteCover must propagate cover_mode=-1 clearing books.cover_hash to NULL")
}

func TestPinPrimaryMoveSplitDeleteFileAndDeleteWork(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	dir := t.TempDir()

	ep := testutil.WriteEPUB(t, dir, "vol1.epub", testutil.EPUB{
		Title: "银河帝国", Author: "阿西莫夫", Cover: true, Salt: "asimov1",
	})
	txt := testutil.WriteFile(t, dir, "《银河帝国》阿西莫夫.txt", []byte("基地序曲内容"))

	bEPUB, _, err := svc.IngestFile(ctx, ep, IngestOptions{AddedBy: uid, Shelf: "太空歌剧"})
	require.NoError(t, err)
	bTXT, _, err := svc.IngestFile(ctx, txt, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	workID := *bEPUB.WorkId

	// Save a KOSync link to bEPUB.Hash so we verify Delete cleans up kosync_links ([R1-9]).
	require.NoError(t, st.WQ.SaveKosyncLink(ctx, db.SaveKosyncLinkParams{
		UserID: uid, Document: "doc-epub-1", BookHash: bEPUB.Hash,
	}))

	// 1. Pin TXT as primary, verify 404 on unknown hash, then unpin.
	_, err = svc.SetWorkPrimaryFile(ctx, uid, workID, new(strings.Repeat("d", 32)))
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, ae.Status)

	pinned, err := svc.SetWorkPrimaryFile(ctx, uid, workID, &bTXT.Hash)
	require.NoError(t, err)
	assert.Equal(t, bTXT.Hash, pinned.Hash)
	require.NotNil(t, pinned.Files)
	assert.Equal(t, bTXT.Hash, (*pinned.Files)[0].Hash)
	assert.True(t, (*pinned.Files)[0].IsPrimary)
	assert.True(t, (*pinned.Files)[0].IsPinned)

	unpinned, err := svc.SetWorkPrimaryFile(ctx, uid, workID, nil)
	require.NoError(t, err)
	assert.Equal(t, bEPUB.Hash, unpinned.Hash, "unpinning restores EPUB format priority")

	// Pin EPUB, then split EPUB into a new work via MoveFile(bEPUB.Hash, nil) ([R1-7]):
	// - uid only materialized bEPUB on "太空歌剧": workA's surviving bTXT must automatically materialize
	//   inheriting "太空歌剧" so workA does NOT vanish from uid's shelf!
	// - workA's pinned_hash pointing to bEPUB must be cleared!
	// - Newly split workC gets a fresh `wk_<32hex>` ID != workID and re-parses EPUB's embedded cover & metadata!
	_, err = svc.SetWorkPrimaryFile(ctx, uid, workID, &bEPUB.Hash)
	require.NoError(t, err)

	splitBook, err := svc.MoveFile(ctx, uid, bEPUB.Hash, nil)
	require.NoError(t, err)
	assert.Equal(t, bEPUB.Hash, splitBook.Hash)
	require.NotNil(t, splitBook.WorkId)
	splitWorkID := *splitBook.WorkId
	assert.NotEqual(t, workID, splitWorkID)
	assert.True(t, splitBook.HasCover, "split EPUB must re-parse its embedded cover")

	// Single-file work cannot split again -> 409 Conflict!
	_, err = svc.MoveFile(ctx, uid, bEPUB.Hash, nil)
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, ae.Status)

	// Surviving workA (now holding only TXT) still retains uid's shelf "太空歌剧"!
	survivingWorkA, err := svc.GetWork(ctx, uid, workID)
	require.NoError(t, err)
	assert.Equal(t, bTXT.Hash, survivingWorkA.Hash)
	require.NotNil(t, survivingWorkA.State.Shelf)
	assert.Equal(t, "太空歌剧", *survivingWorkA.State.Shelf, "surviving work must preserve shelf via materialized surviving file")

	// Move EPUB back into workID (`MoveFile(bEPUB.Hash, &workID)`): splitWorkID had 0 remaining files so it is cleaned up!
	movedBack, err := svc.MoveFile(ctx, uid, bEPUB.Hash, &workID)
	require.NoError(t, err)
	assert.Equal(t, workID, *movedBack.WorkId)
	hasSplit, err := svc.HasWork(ctx, splitWorkID)
	require.NoError(t, err)
	assert.False(t, hasSplit, "emptied source work must be deleted")

	// Delete single file bEPUB (`Delete`):
	// - kosync_links for bEPUB deleted;
	// - bEPUB tombstoned in `books`;
	// - workID survives with bTXT and keeps shelf "太空歌剧"!
	require.NoError(t, svc.Delete(ctx, bEPUB.Hash))
	_, err = st.Q.GetKosyncLink(ctx, db.GetKosyncLinkParams{UserID: uid, Document: "doc-epub-1"})
	assert.True(t, store.IsNotFound(err), "Delete must purge kosync_links for deleted file")

	afterFileDel, err := svc.GetWork(ctx, uid, workID)
	require.NoError(t, err)
	assert.Equal(t, bTXT.Hash, afterFileDel.Hash)
	require.NotNil(t, afterFileDel.State.Shelf)
	assert.Equal(t, "太空歌剧", *afterFileDel.State.Shelf)

	// DeleteWork deletes the entire work, remaining physical files, cover, and user_work_states.
	txtFileInfo, err := svc.BookFile(ctx, bTXT.Hash)
	require.NoError(t, err)
	require.NoError(t, svc.DeleteWork(ctx, workID))
	_, statTXT := os.Stat(txtFileInfo.Path)
	assert.True(t, os.IsNotExist(statTXT))
	_, err = svc.GetWork(ctx, uid, workID)
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, ae.Status)
}

func TestCBRMixedWorkIsolation(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	cbrHash := strings.Repeat("c", 32)
	pdfHash := strings.Repeat("d", 32)
	pureCBRHash := strings.Repeat("e", 32)
	mixedWorkID := "wk_" + cbrHash
	pureWorkID := "wk_" + pureCBRHash

	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		// Pure CBR work
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: pureWorkID, PrimaryHash: pureCBRHash, Title: "PureCBR", Authors: `["A"]`,
			NormTitle: "purecbr", NormAuthor: "a", Tags: "[]", WorkType: "comic", LockedFields: "[]",
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: pureCBRHash, WorkID: pureWorkID, Format: "CBR", Size: 10, FileName: "p.cbr",
			OriginalFilename: "p.cbr", FilenameMd5: pureCBRHash, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}

		// Mixed CBR + PDF work (PDF > CBR in automatic primary_hash!)
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: mixedWorkID, PrimaryHash: pdfHash, Title: "MixedComic", Authors: `["A"]`,
			NormTitle: "mixedcomic", NormAuthor: "a", Tags: "[]", WorkType: "comic", LockedFields: "[]",
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: cbrHash, WorkID: mixedWorkID, Format: "CBR", Size: 10, FileName: "m.cbr",
			OriginalFilename: "m.cbr", FilenameMd5: cbrHash, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: pdfHash, WorkID: mixedWorkID, Format: "PDF", Size: 20, FileName: "m.pdf",
			OriginalFilename: "m.pdf", FilenameMd5: pdfHash, CreatedAt: now, UpdatedAt: now,
		})
	}))

	// Pure CBR SetState -> 409 Conflict (ADR 0012).
	shelf := "漫画"
	_, err := svc.SetState(ctx, uid, pureCBRHash, &shelf, true, nil, false)
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, ae.Status)

	// Mixed CBR + PDF SetState on cbrHash -> succeeds by materializing pdfHash, NEVER inserting CBR into `books`!
	got, err := svc.SetState(ctx, uid, cbrHash, &shelf, true, nil, false)
	require.NoError(t, err)
	assert.Equal(t, cbrHash, got.Hash)
	require.NotNil(t, got.State.Shelf)
	assert.Equal(t, "漫画", *got.State.Shelf)

	_, err = st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: cbrHash})
	assert.True(t, store.IsNotFound(err), "CBR must NEVER be inserted into Readest books table")
	pdfBook, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: pdfHash})
	require.NoError(t, err)
	require.NotNil(t, pdfBook.GroupName)
	assert.Equal(t, "漫画", *pdfBook.GroupName)
}

func TestScanDuplicatesONAndBatchMergeWorks(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	dir := t.TempDir()

	// Seed:
	// 1. 60-volume manga set sharing box-set ISBN 9787500000018 (must NOT report cross-volume false duplicates!),
	//    plus a real PDF duplicate of Vol 1 (MUST be caught in `isbn:9787500000018|v:1` -> high/isbn)!
	now := time.Now().UnixMilli()
	var vol1EPUBWorkID, vol1PDFWorkID string
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for v := 1; v <= 60; v++ {
			h := fmt.Sprintf("a%031x", v)
			wid := "wk_" + h
			title := fmt.Sprintf("龙珠 第%d卷", v)
			idx := float64(v)
			if err := q.InsertWork(ctx, db.InsertWorkParams{
				ID: wid, PrimaryHash: h, Title: title, Authors: `["鸟山明"]`,
				NormTitle: store.NormWorkTitle(title), NormAuthor: store.NormWorkAuthor("鸟山明"),
				Series: "龙珠", SeriesIndex: &idx, Isbn: "9787500000018", Tags: `["热血"]`,
				WorkType: "published", LockedFields: "[]", CreatedAt: now + int64(v), UpdatedAt: now + int64(v),
			}); err != nil {
				return err
			}
			if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: h, WorkID: wid, Format: "EPUB", Size: 100, FileName: h + ".epub",
				OriginalFilename: fmt.Sprintf("DragonBall_v%02d.epub", v), FilenameMd5: h,
				CreatedAt: now + int64(v), UpdatedAt: now + int64(v),
			}); err != nil {
				return err
			}
			if v == 1 {
				vol1EPUBWorkID = wid
			}
		}
		// Duplicate separate work for Vol 1 (PDF, pinned to its hash, with extra tag "童年")
		hDup := fmt.Sprintf("b%031x", 1)
		vol1PDFWorkID = "wk_" + hDup
		idx1 := 1.0
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: vol1PDFWorkID, PrimaryHash: hDup, PinnedHash: &hDup, Title: "龙珠 第一卷", Authors: `["鸟山明"]`,
			NormTitle: store.NormWorkTitle("龙珠 第一卷"), NormAuthor: store.NormWorkAuthor("鸟山明"),
			Series: "龙珠", SeriesIndex: &idx1, Isbn: "9787500000018", Tags: `["童年"]`,
			WorkType: "published", LockedFields: "[]", CreatedAt: now + 500, UpdatedAt: now + 500,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: hDup, WorkID: vol1PDFWorkID, Format: "PDF", Size: 200, FileName: hDup + ".pdf",
			OriginalFilename: "DragonBall_v01.pdf", FilenameMd5: hDup, CreatedAt: now + 500, UpdatedAt: now + 500,
		})
	}))

	// 2. Medium-confidence edition pair: "三体" vs "三体（精校版）" (created separately because titles differ).
	epBase := testutil.WriteEPUB(t, dir, "santi1.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", Description: "地球往事", Salt: "st1",
	})
	epEd := testutil.WriteEPUB(t, dir, "santi_ed.epub", testutil.EPUB{
		Title: "三体（精校版）", Author: "刘慈欣", Cover: true, Salt: "st2",
	})
	bBase, _, cwBase, err := svc.IngestFileDetailed(ctx, epBase, IngestOptions{AddedBy: uid, Shelf: "刘慈欣"})
	require.NoError(t, err)
	assert.True(t, cwBase)
	bEd, _, cwEd, err := svc.IngestFileDetailed(ctx, epEd, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	assert.True(t, cwEd, "edition suffix stays separate on conservative auto-ingest, caught by ScanDuplicates medium")

	// Paginate ScanDuplicates with limit=1 to verify `(confidenceRank ASC, minWorkId ASC)` keyset cursor!
	dupP1, err := svc.ScanDuplicates(ctx, uid, 1, "")
	require.NoError(t, err)
	assert.Equal(t, 2, dupP1.Total, "only Vol 1 duplicate and edition pair must be reported; Volumes 2..60 must NOT collide")
	require.Len(t, dupP1.Items, 1)
	assert.Equal(t, model.ConfidenceHigh, dupP1.Items[0].Confidence)
	assert.Equal(t, model.DuplicateReasonIsbn, dupP1.Items[0].Reason)
	assert.Equal(t, vol1EPUBWorkID, dupP1.Items[0].SuggestedTargetWorkId, "EPUB outranks PDF for suggestedTargetWorkId")
	require.NotNil(t, dupP1.NextCursor)

	dupP2, err := svc.ScanDuplicates(ctx, uid, 1, *dupP1.NextCursor)
	require.NoError(t, err)
	assert.Equal(t, 2, dupP2.Total)
	require.Len(t, dupP2.Items, 1)
	assert.Equal(t, model.ConfidenceMedium, dupP2.Items[0].Confidence)
	assert.Equal(t, model.DuplicateReasonEditionTitle, dupP2.Items[0].Reason)
	assert.Equal(t, *bEd.WorkId, dupP2.Items[0].SuggestedTargetWorkId, "work with cover outranks coverless work")
	assert.Nil(t, dupP2.NextCursor)

	// MergeWorks validation ([R2-3]):
	// - Self-merge -> 400
	_, err = svc.MergeWorks(ctx, uid, []model.MergeWorksItem{{TargetWorkId: vol1EPUBWorkID, SourceWorkIds: []string{vol1EPUBWorkID}}})
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)

	// - Overlapping workIds across batch -> 400
	_, err = svc.MergeWorks(ctx, uid, []model.MergeWorksItem{
		{TargetWorkId: vol1EPUBWorkID, SourceWorkIds: []string{vol1PDFWorkID}},
		{TargetWorkId: *bBase.WorkId, SourceWorkIds: []string{vol1PDFWorkID}},
	})
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)

	// - Nonexistent workId in batch -> 404 (and rolls back whole batch!)
	_, err = svc.MergeWorks(ctx, uid, []model.MergeWorksItem{
		{TargetWorkId: vol1EPUBWorkID, SourceWorkIds: []string{vol1PDFWorkID}},
		{TargetWorkId: *bBase.WorkId, SourceWorkIds: []string{"wk_" + strings.Repeat("0", 32)}},
	})
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, ae.Status)
	stillThere, err := svc.HasWork(ctx, vol1PDFWorkID)
	require.NoError(t, err)
	assert.True(t, stillThere, "failed batch MergeWorks must roll back atomically")

	// Execute valid atomic batch MergeWorks for BOTH groups:
	// - Group 1: target vol1EPUBWorkID (pinned_hash == nil), source vol1PDFWorkID (had pinned_hash == PDF!) ->
	//   target MUST NOT inherit source's pinned_hash ([R2-3]), so EPUB remains primary, tags union ["热血","童年"]!
	// - Group 2: target *bBase.WorkId (no cover, shelf "刘慈欣"), source *bEd.WorkId (has cover) ->
	//   target zero-copy adopts source cover!
	edCoverFile, _, err := svc.CoverFile(ctx, bEd.Hash)
	require.NoError(t, err)

	mergedRes, err := svc.MergeWorks(ctx, uid, []model.MergeWorksItem{
		{TargetWorkId: vol1EPUBWorkID, SourceWorkIds: []string{vol1PDFWorkID}},
		{TargetWorkId: *bBase.WorkId, SourceWorkIds: []string{*bEd.WorkId}},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, mergedRes.MergedWorks)
	require.Len(t, mergedRes.Items, 2)

	m1 := mergedRes.Items[0]
	assert.Equal(t, model.BookFormatEPUB, m1.Format, "source pinned_hash must NOT override target's automatic primary selection")
	assert.ElementsMatch(t, []string{"热血", "童年"}, m1.Tags)
	require.NotNil(t, m1.Files)
	assert.Len(t, *m1.Files, 2)
	assert.False(t, (*m1.Files)[0].IsPinned)
	assert.False(t, (*m1.Files)[1].IsPinned)

	m2 := mergedRes.Items[1]
	assert.True(t, m2.HasCover, "coverless target must zero-copy adopt source cover")
	require.NotNil(t, m2.State.Shelf)
	assert.Equal(t, "刘慈欣", *m2.State.Shelf)
	_, statAdopted := os.Stat(edCoverFile.Path)
	assert.NoError(t, statAdopted, "zero-copy adopted cover file must remain intact on disk")

	// Re-scanning duplicates now returns 0 clusters!
	dupAfter, err := svc.ScanDuplicates(ctx, uid, 50, "")
	require.NoError(t, err)
	assert.Equal(t, 0, dupAfter.Total)
}

func TestScanDuplicatesFilenameVolumeBucketsPreventMangaFalseCluster(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Seed OnePiece_v01.cbz .. OnePiece_v100.cbz with identical <Title>One Piece</Title>, identical author,
	// and nil series_index (e.g. non-numeric <Number>第N卷</Number>), plus one real PDF duplicate of v01!
	var v01CBZWorkID, v01PDFWorkID string
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for v := 1; v <= 100; v++ {
			h := fmt.Sprintf("c%031x", v)
			wid := "wk_" + h
			if err := q.InsertWork(ctx, db.InsertWorkParams{
				ID: wid, PrimaryHash: h, Title: "One Piece", Authors: `["尾田荣一郎"]`,
				NormTitle: store.NormWorkTitle("One Piece"), NormAuthor: store.NormWorkAuthor("尾田荣一郎"),
				Series: "One Piece", SeriesIndex: nil, Tags: "[]", WorkType: "comic", LockedFields: "[]",
				CreatedAt: now + int64(v), UpdatedAt: now + int64(v),
			}); err != nil {
				return err
			}
			if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: h, WorkID: wid, Format: "CBZ", Size: 100, FileName: h + ".cbz",
				OriginalFilename: fmt.Sprintf("OnePiece_v%02d.cbz", v), FilenameMd5: h,
				CreatedAt: now + int64(v), UpdatedAt: now + int64(v),
			}); err != nil {
				return err
			}
			if v == 1 {
				v01CBZWorkID = wid
			}
		}
		hDup := fmt.Sprintf("d%031x", 1)
		v01PDFWorkID = "wk_" + hDup
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: v01PDFWorkID, PrimaryHash: hDup, Title: "One Piece", Authors: `["尾田荣一郎"]`,
			NormTitle: store.NormWorkTitle("One Piece"), NormAuthor: store.NormWorkAuthor("尾田荣一郎"),
			Series: "One Piece", SeriesIndex: nil, Tags: "[]", WorkType: "comic", LockedFields: "[]",
			CreatedAt: now + 500, UpdatedAt: now + 500,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: hDup, WorkID: v01PDFWorkID, Format: "PDF", Size: 200, FileName: hDup + ".pdf",
			OriginalFilename: "OnePiece_v01.pdf", FilenameMd5: hDup, CreatedAt: now + 500, UpdatedAt: now + 500,
		})
	}))

	dups, err := svc.ScanDuplicates(ctx, uid, 50, "")
	require.NoError(t, err)
	assert.Equal(t, 1, dups.Total, "OnePiece_v01..v100.cbz must land in per-volume buckets; only v01 CBZ+PDF is a duplicate")
	require.Len(t, dups.Items, 1)
	require.Len(t, dups.Items[0].Works, 2)
	assert.ElementsMatch(t, []string{*dups.Items[0].Works[0].WorkId, *dups.Items[0].Works[1].WorkId}, []string{v01CBZWorkID, v01PDFWorkID})
}

func TestMergeWorksHonorsLocksClearsDanglingCoverAndRequeuesScrape(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, "lib.db"))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	now := time.Now().UnixMilli()
	const uid = "u1"
	require.NoError(t, st.WQ.CreateUser(ctx, db.CreateUserParams{
		ID: uid, Username: "u1", PasswordHash: "x", IsAdmin: 1, CreatedAt: now, UpdatedAt: now,
	}))

	svc, err := New(st, dir, 64<<20, true) // autoScrape = true!
	require.NoError(t, err)
	var wakeCount atomic.Int32
	svc.OnScrapeQueued = func() { wakeCount.Add(1) }

	epTarget := testutil.WriteEPUB(t, dir, "target.epub", testutil.EPUB{
		Title: "LockedTarget", Author: "AuthorT", Cover: true, Salt: "lt1",
	})
	epSrc := testutil.WriteEPUB(t, dir, "src.epub", testutil.EPUB{
		Title: "SrcEdition", Author: "AuthorT", ISBN: "9787536692930", Series: "DirtySeries",
		Description: "UsefulDesc", Cover: true, Salt: "ls1",
	})
	bTarget, _, err := svc.IngestFile(ctx, epTarget, IngestOptions{AddedBy: uid, Shelf: "Curated"})
	require.NoError(t, err)
	bSrc, _, err := svc.IngestFile(ctx, epSrc, IngestOptions{AddedBy: uid, Shelf: "Raw"})
	require.NoError(t, err)
	// Give src dirty tags and verify user's src `books` row currently has a non-nil cover_hash.
	_, err = svc.UpdateMetadata(ctx, uid, bSrc.Hash, model.BookMetadataPatch{Tags: &[]string{"dirty-tag"}})
	require.NoError(t, err)
	srcBookBefore, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: bSrc.Hash})
	require.NoError(t, err)
	require.NotNil(t, srcBookBefore.CoverHash)
	srcCovFile, _, err := svc.CoverFile(ctx, bSrc.Hash)
	require.NoError(t, err)

	// On target:
	// 1. DeleteCover -> locks `cover` as empty!
	// 2. UpdateMetadata -> locks `series = ""` and `tags = ["curated"]`!
	// 3. Mark target's scrape_jobs as `no_match` so we prove MergeWorks re-enqueues `pending`!
	_, err = svc.DeleteCover(ctx, uid, bTarget.Hash)
	require.NoError(t, err)
	_, err = svc.UpdateMetadata(ctx, uid, bTarget.Hash, model.BookMetadataPatch{
		Series: new(""),
		Tags:   &[]string{"curated"},
	})
	require.NoError(t, err)
	require.NoError(t, st.WQ.UpdateScrapeJob(ctx, db.UpdateScrapeJobParams{
		Status: "no_match", Attempts: 1, NextRunAt: now, LastError: "", UpdatedAt: now, WorkID: *bTarget.WorkId,
	}))
	wakeCount.Store(0)

	merged, err := svc.MergeWorks(ctx, uid, []model.MergeWorksItem{
		{TargetWorkId: *bTarget.WorkId, SourceWorkIds: []string{*bSrc.WorkId}},
	})
	require.NoError(t, err)
	require.Len(t, merged.Items, 1)
	m := merged.Items[0]

	// Locked-empty cover, locked-empty series, and locked tags MUST NOT be overwritten by src;
	// unlocked empty ISBN and Description MUST be adopted from src!
	assert.False(t, m.HasCover, "locked empty cover on target must never be overwritten by source cover")
	assert.Nil(t, m.Series, "locked empty series on target must never be overwritten by source series")
	assert.Equal(t, []string{"curated"}, m.Tags, "locked tags on target must never union source's dirty tags")
	require.NotNil(t, m.Isbn)
	assert.Equal(t, "9787536692930", *m.Isbn, "unlocked empty ISBN must be complemented from source")
	require.NotNil(t, m.Description)
	assert.Equal(t, "UsefulDesc", *m.Description)

	// Source cover file on disk must be deleted AND srcBook's dangling `cover_hash` must be cleared to NULL (`coverMode = -1`)!
	_, statSrcCov := os.Stat(srcCovFile.Path)
	assert.True(t, os.IsNotExist(statSrcCov), "superseded source cover must be removed from disk")
	srcBookAfter, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: uid, BookHash: bSrc.Hash})
	require.NoError(t, err)
	assert.Nil(t, srcBookAfter.CoverHash, "MergeWorks with coverless target must clear migrated books.cover_hash to NULL")

	// Scrape job on target (still missing unlocked Publisher/Published/Language) must be re-queued as `pending` + woken!
	sj, err := st.Q.GetScrapeJob(ctx, *bTarget.WorkId)
	require.NoError(t, err)
	assert.Equal(t, "pending", sj.Status, "MergeWorks must re-enqueue scrape job when target has empty unlocked fields")
	assert.GreaterOrEqual(t, wakeCount.Load(), int32(1), "MergeWorks must wake scraper")
}

func TestConcurrentDeleteWorkReingestCoverRacesAndSymlinkCopy(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	dir := t.TempDir()

	// 1. Relative symlink `sub/link.epub -> ../real.epub`: `placeFile` must copy real bytes, never hard-link broken symlink!
	_ = testutil.WriteEPUB(t, dir, "real.epub", testutil.EPUB{Title: "SymlinkBook", Author: "Auth", Salt: "sym1"})
	subDir := filepath.Join(dir, "sub")
	require.NoError(t, os.MkdirAll(subDir, 0o755))
	relLink := filepath.Join(subDir, "link.epub")
	require.NoError(t, os.Symlink("../real.epub", relLink))

	bSym, created, err := svc.IngestFile(ctx, relLink, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	assert.True(t, created)
	bfSym, err := svc.BookFile(ctx, bSym.Hash)
	require.NoError(t, err)
	lfi, err := os.Lstat(bfSym.Path)
	require.NoError(t, err)
	assert.Zero(t, lfi.Mode()&os.ModeSymlink, "stored library file must be a regular file, never a symlink")
	data, err := os.ReadFile(bfSym.Path)
	require.NoError(t, err)
	assert.NotEmpty(t, data)

	// 2. Concurrent DeleteWork + IngestFile on the same file hash: whenever DB says the book exists after settle,
	//    its physical file MUST exist on disk (zero TOCTOU orphan deletion)!
	raceEPUB := testutil.WriteEPUB(t, dir, "race.epub", testutil.EPUB{Title: "RaceBook", Author: "RaceAuth", Cover: true, Salt: "rc1"})
	for round := 0; round < 12; round++ {
		b0, _, err := svc.IngestFile(ctx, raceEPUB, IngestOptions{AddedBy: uid})
		require.NoError(t, err)
		wid := *b0.WorkId
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = svc.DeleteWork(ctx, wid)
		}()
		go func() {
			defer wg.Done()
			_, _, _ = svc.IngestFile(ctx, raceEPUB, IngestOptions{AddedBy: uid})
		}()
		wg.Wait()

		hasB, err := svc.HasBook(ctx, b0.Hash)
		require.NoError(t, err)
		if hasB {
			f, err := svc.BookFile(ctx, b0.Hash)
			require.NoError(t, err)
			_, statErr := os.Stat(f.Path)
			require.NoError(t, statErr, "round %d: live DB book must NEVER have its physical file deleted by racing DeleteWork", round)
		}
	}

	// 3. Concurrent SetCover(epubHash, sameImage) + DeleteCover(txtHash) on the same multi-format work:
	//    when `works.cover_file != ""` after settle, the cover file MUST exist on disk!
	epCov := testutil.WriteEPUB(t, dir, "cov_ep.epub", testutil.EPUB{Title: "CovRace", Author: "CovAuth", Salt: "cv1"})
	txCov := testutil.WriteFile(t, dir, "《CovRace》CovAuth.txt", []byte("cover race body"))
	bEP, _, err := svc.IngestFile(ctx, epCov, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	bTX, _, err := svc.IngestFile(ctx, txCov, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	require.Equal(t, *bEP.WorkId, *bTX.WorkId)
	covWorkID := *bEP.WorkId
	imgBytes := append(testutil.PNG(t), []byte("same-content-addressed-cover")...)

	for round := 0; round < 16; round++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = svc.SetCover(ctx, uid, bEP.Hash, imgBytes)
		}()
		go func() {
			defer wg.Done()
			_, _ = svc.DeleteCover(ctx, uid, bTX.Hash)
		}()
		wg.Wait()

		wCur, err := st.Q.GetWork(ctx, covWorkID)
		require.NoError(t, err)
		if wCur.CoverFile != "" {
			_, statErr := os.Stat(svc.workCoverPath(wCur.CoverFile))
			require.NoError(t, statErr, "round %d: non-empty works.cover_file must exist on disk after concurrent SetCover/DeleteCover", round)
		}
	}

	// 4. Mixed CBR + EPUB/TXT ingest with Shelf on CBR materializes readable sibling onto the requested shelf!
	cbrPath := testutil.WriteFile(t, dir, "mixed_shelf.cbr", []byte("Rar!\x1a\x07\x01\x00cbr-mixed-shelf"))
	bCBR, _, err := svc.IngestFile(ctx, cbrPath, IngestOptions{AddedBy: uid, WorkID: covWorkID, Shelf: "混合漫画架"})
	require.NoError(t, err)
	require.NotNil(t, bCBR.State.Shelf)
	assert.Equal(t, "混合漫画架", *bCBR.State.Shelf, "ingesting CBR with Shelf onto a mixed work must materialize readable sibling onto shelf")
}
