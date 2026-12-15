package serial_test

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/library"
	"bookroom/internal/packager"
	"bookroom/internal/serial"
	"bookroom/internal/store"
	"bookroom/internal/testutil"
)

func readZipEntry(t *testing.T, zipPath, name string) []byte {
	t.Helper()
	zr, err := zip.OpenReader(zipPath)
	require.NoError(t, err)
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			require.NoError(t, err)
			b, err := io.ReadAll(rc)
			_ = rc.Close()
			require.NoError(t, err)
			return b
		}
	}
	t.Fatalf("zip entry %q not found in %s", name, zipPath)
	return nil
}

// Phase 0 Acceptance Test #3:
// 5-chapter EPUB3 ingest -> write progress + ch2 highlight CFI -> change global ReplaceRule
// -> append 5 new chapters -> verify ch1..5 bytes 100% identical, meta_hash identical,
// progress & CFI migrated to new_hash, old_hash tombstoned, TX rollback cleans orphan file,
// and TXT export is strictly one-shot static snapshot (isSerial=false).
func TestSerialEPUB3UpdateCFIPreservationAndOrphanCleanup(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	// Create a test user for Readest books/book_configs/book_notes rows.
	now := time.Now().UnixMilli()
	_, err = st.W.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, is_admin, created_at, updated_at) VALUES ('u1', 'alice', 'hash', 1, ?, ?)`, now, now)
	require.NoError(t, err)

	svc := serial.New(st, dataDir)

	// 1. Ingest initial 5-chapter EPUB3 with initial ReplaceRule ("AD_V1" -> "").
	initChapters := make([]serial.ChapterInput, 5)
	for i := range 5 {
		initChapters[i] = serial.ChapterInput{
			Index:   i,
			Title:   fmt.Sprintf("第%d章 起点", i+1),
			URL:     fmt.Sprintf("https://uaa.example/ch/%d", i+1),
			Content: fmt.Sprintf("这是第%d章的正文内容，包含关键情节。\nAD_V1\n继续第二段。", i+1),
		}
	}
	rulesV1 := []legado.ReplaceRule{
		{Name: "StripV1", Pattern: "AD_V1", Replacement: "", ScopeContent: true, IsEnabled: true, IsRegex: false},
	}
	res1, err := svc.IngestBook(ctx, serial.IngestInput{
		UserID:       "u1",
		Shelf:        "玄幻",
		SourceID:     "src_uaa",
		BookURL:      "https://uaa.example/book/42",
		TocURL:       "https://uaa.example/toc/42",
		Title:        "深空彼岸",
		Author:       "辰东",
		Description:  "浩瀚宇宙中的新篇章。",
		Tags:         []string{"玄幻", "连载"},
		Format:       "EPUB",
		Chapters:     initChapters,
		ReplaceRules: rulesV1,
	})
	require.NoError(t, err)
	require.True(t, res1.IsSerial)
	require.True(t, svc.IsSerialWork(ctx, res1.WorkID))
	require.Equal(t, 5, res1.ChapterCount)
	require.FileExists(t, res1.FilePath)

	// Snapshot original chapters 1..5 XHTML bytes from EPUB v1.
	origChBytes := make([][]byte, 5)
	for i := range 5 {
		origChBytes[i] = readZipEntry(t, res1.FilePath, "OEBPS/"+packager.ChapterFilename(i))
		require.NotContains(t, string(origChBytes[i]), "AD_V1")
		require.Contains(t, string(origChBytes[i]), "关键情节")
	}

	// 2. Write Readest reading progress (book_configs) and chapter-2 highlight CFI (book_notes).
	const ch2CFI = "epubcfi(/6/6[ch-000002]!/4/2/4,/1:0,/1:12)"
	_, err = st.W.ExecContext(ctx, `
INSERT INTO book_configs (user_id, book_hash, meta_hash, location, progress, created_at, updated_at)
VALUES ('u1', ?, ?, ?, '[2,5]', ?, ?)`, res1.Hash, res1.MetaHash, ch2CFI, now, now)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `
INSERT INTO book_notes (user_id, book_hash, id, meta_hash, type, cfi, text, note, created_at, updated_at)
VALUES ('u1', ?, 'note-1', ?, 'annotation', ?, '这是第2章的正文内容', '精彩伏笔', ?, ?)`,
		res1.Hash, res1.MetaHash, ch2CFI, now, now)
	require.NoError(t, err)

	// 3. Change global ReplaceRule to mutate "关键情节" -> "REPLACED" and strip "AD_V2".
	// Old chapters MUST NOT be rewritten so chapter-2 CFI stays 100% intact!
	rulesV2 := []legado.ReplaceRule{
		{Name: "MutateOldWord", Pattern: "关键情节", Replacement: "REPLACED", ScopeContent: true, IsEnabled: true, IsRegex: false},
		{Name: "StripV2", Pattern: "AD_V2", Replacement: "", ScopeContent: true, IsEnabled: true, IsRegex: false},
	}
	nextChapters := make([]serial.ChapterInput, 5)
	for i := range 5 {
		nextChapters[i] = serial.ChapterInput{
			Index:   5 + i,
			Title:   fmt.Sprintf("第%d章 续篇", 6+i),
			URL:     fmt.Sprintf("https://uaa.example/ch/%d", 6+i),
			Content: fmt.Sprintf("这是第%d章的新增正文，包含关键情节。\nAD_V2", 6+i),
		}
	}

	// 4. First test TX failure orphan cleanup: inject failure before commit.
	svc.TestHookFailBeforeCommit = func() error { return errors.New("simulated sqlite commit error") }
	_, failErr := svc.AppendChapters(ctx, res1.WorkID, nextChapters, rulesV2, "src_uaa")
	require.Error(t, failErr)
	svc.TestHookFailBeforeCommit = nil

	// Verify ONLY the original EPUB exists under library/ (zero orphan file left on disk!).
	var epubCount int
	err = filepath.WalkDir(filepath.Join(dataDir, "library"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".epub" {
			epubCount++
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, epubCount, "failed TX must delete newly written orphan EPUB file")

	// 5. Run real incremental append update.
	res2, err := svc.AppendChapters(ctx, res1.WorkID, nextChapters, rulesV2, "src_uaa")
	require.NoError(t, err)
	require.NotEqual(t, res1.Hash, res2.Hash, "new EPUB must have new content-addressed hash")
	require.Equal(t, res1.MetaHash, res2.MetaHash, "meta_hash must stay strictly identical across versions")
	require.Equal(t, 10, res2.ChapterCount)
	require.Equal(t, 5, res2.AddedCount)

	// Assert chapters 1..5 bytes are 100% byte-for-byte identical (even though ReplaceRule changed!).
	for i := range 5 {
		got := readZipEntry(t, res2.FilePath, "OEBPS/"+packager.ChapterFilename(i))
		require.Equal(t, origChBytes[i], got, "old chapter %d bytes must stay immutable for CFI stability", i+1)
	}
	// Assert new chapters 6..10 applied the new ReplaceRule (AD_V2 stripped, 关键情节 -> REPLACED).
	ch6 := string(readZipEntry(t, res2.FilePath, "OEBPS/"+packager.ChapterFilename(5)))
	require.NotContains(t, ch6, "AD_V2")
	require.Contains(t, ch6, "REPLACED")

	// Verify progress (book_configs) & highlight CFI (book_notes) migrated to new_hash, old_hash tombstoned.
	var newLoc string
	err = st.R.QueryRowContext(ctx, `SELECT location FROM book_configs WHERE user_id='u1' AND book_hash=? AND deleted_at IS NULL`, res2.Hash).Scan(&newLoc)
	require.NoError(t, err)
	require.Equal(t, ch2CFI, newLoc)

	var oldDeleted int64
	err = st.R.QueryRowContext(ctx, `SELECT deleted_at FROM book_configs WHERE user_id='u1' AND book_hash=?`, res1.Hash).Scan(&oldDeleted)
	require.NoError(t, err)
	require.Greater(t, oldDeleted, int64(0))

	var noteCFI, noteBody string
	err = st.R.QueryRowContext(ctx, `SELECT cfi, note FROM book_notes WHERE user_id='u1' AND book_hash=? AND id='note-1' AND deleted_at IS NULL`, res2.Hash).Scan(&noteCFI, &noteBody)
	require.NoError(t, err)
	require.Equal(t, ch2CFI, noteCFI)
	require.Equal(t, "精彩伏笔", noteBody)

	var verCount int
	err = st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM book_versions WHERE work_id=? AND old_hash=? AND new_hash=?`, res1.WorkID, res1.Hash, res2.Hash).Scan(&verCount)
	require.NoError(t, err)
	require.Equal(t, 1, verCount)

	// Verify old library_books row is tombstoned with superseded_at and excluded from active work file list.
	var supAt int64
	err = st.R.QueryRowContext(ctx, `SELECT superseded_at FROM library_books WHERE hash=?`, res1.Hash).Scan(&supAt)
	require.NoError(t, err)
	require.Greater(t, supAt, int64(0), "old library_books revision must be tombstoned")
	var activeCount int
	err = st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_books WHERE work_id=? AND superseded_at IS NULL`, res1.WorkID).Scan(&activeCount)
	require.NoError(t, err)
	require.Equal(t, 1, activeCount, "only newest serial revision should appear active under work")

	// 5b. Full RebuildAllChapters (rescrape) MUST migrate book_notes as well as books and book_configs,
	// and tombstone res2.Hash in library_books.
	allTen := append(append([]serial.ChapterInput(nil), initChapters...), nextChapters...)
	res3, err := svc.RebuildAllChapters(ctx, res1.WorkID, allTen, rulesV2, "src_uaa")
	require.NoError(t, err)
	require.NotEqual(t, res2.Hash, res3.Hash)
	var rebuiltNote string
	err = st.R.QueryRowContext(ctx, `SELECT note FROM book_notes WHERE user_id='u1' AND book_hash=? AND id='note-1' AND deleted_at IS NULL`, res3.Hash).Scan(&rebuiltNote)
	require.NoError(t, err)
	require.Equal(t, "精彩伏笔", rebuiltNote, "RebuildAllChapters MUST preserve book_notes")
	var res2Sup int64
	err = st.R.QueryRowContext(ctx, `SELECT superseded_at FROM library_books WHERE hash=?`, res2.Hash).Scan(&res2Sup)
	require.NoError(t, err)
	require.Greater(t, res2Sup, int64(0))
	err = st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_books WHERE work_id=? AND superseded_at IS NULL`, res1.WorkID).Scan(&activeCount)
	require.NoError(t, err)
	require.Equal(t, 1, activeCount)

	// 6. Verify static TXT ingest is strictly one-shot (isSerial=false, AppendChapters rejected).
	txtRes, err := svc.IngestBook(ctx, serial.IngestInput{
		UserID:   "u1",
		SourceID: "src_uaa",
		Title:    "一次性TXT快照",
		Author:   "作者丙",
		Format:   "TXT",
		Chapters: initChapters[:2],
	})
	require.NoError(t, err)
	require.False(t, txtRes.IsSerial)
	require.False(t, svc.IsSerialWork(ctx, txtRes.WorkID))
	_, err = svc.AppendChapters(ctx, txtRes.WorkID, nextChapters[:1], nil, "")
	require.Error(t, err, "static TXT snapshots must not support in-place serial updates")
}

// deterministicText returns stable, poorly-compressible text. Sized so partialMD5's sparse
// samples (1 KiB at offsets 1024<<2i) all land inside the chapter payload, never in the
// trailing content.opf that carries the random dc:identifier: identical chapters then yield
// an identical content-addressed bookHash across separately generated work IDs.
func deterministicText(seed string, n int) string {
	sum := sha256.Sum256([]byte(seed))
	var b strings.Builder
	b.Grow(n + sha256.Size*2)
	for b.Len() < n {
		sum = sha256.Sum256(sum[:])
		b.WriteString(hex.EncodeToString(sum[:]))
	}
	return b.String()[:n]
}

func identicalChapters(n int) []serial.ChapterInput {
	chapters := make([]serial.ChapterInput, n)
	for i := range n {
		chapters[i] = serial.ChapterInput{
			Index:   i,
			Title:   fmt.Sprintf("第%d章 星海", i+1),
			URL:     fmt.Sprintf("https://uaa.example/ch/%d", i+1),
			Content: deterministicText(fmt.Sprintf("seed-%d", i), 64<<10),
		}
	}
	return chapters
}

func openTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UnixMilli()
	for _, u := range []struct {
		id, name string
		admin    int
	}{{"u1", "alice", 1}, {"u2", "bob", 0}} {
		_, err = st.W.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, is_admin, created_at, updated_at) VALUES (?, ?, 'hash', ?, ?, ?)`, u.id, u.name, u.admin, now, now)
		require.NoError(t, err)
	}
	return st, dataDir
}

func TestSerialMillisecondTimestampsCoverWorkStateAndReferenceMigration(t *testing.T) {
	ctx := context.Background()
	st, dataDir := openTestStore(t)
	now := time.Now().UnixMilli()

	svc := serial.New(st, dataDir)
	chapters := []serial.ChapterInput{
		{Index: 0, Title: "第一章", URL: "https://example/1", Content: "第一章正文"},
		{Index: 1, Title: "第二章", URL: "https://example/2", Content: "第二章正文"},
	}
	res1, err := svc.IngestBook(ctx, serial.IngestInput{
		UserID:     "u1",
		Shelf:      " 玄幻 / 连载 ",
		SourceID:   "src",
		BookURL:    "https://example/book",
		Title:      "时序连载",
		Author:     "作者甲",
		Format:     "EPUB",
		Chapters:   chapters,
		CoverBytes: testutil.PNG(t),
		CoverMIME:  "image/png",
	})
	require.NoError(t, err)
	require.True(t, res1.IsSerial)
	require.FileExists(t, res1.FilePath)

	var workCreated, workUpdated int64
	var coverFile, coverHash string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT created_at, updated_at, cover_file, cover_hash FROM works WHERE id = ?`, res1.WorkID).Scan(&workCreated, &workUpdated, &coverFile, &coverHash))
	require.Greater(t, workCreated, int64(1_000_000_000_000))
	require.Greater(t, workUpdated, int64(1_000_000_000_000))
	require.NotEmpty(t, coverFile)
	require.NotEmpty(t, coverHash)
	coverPath := filepath.Join(dataDir, "covers", coverFile[:2], coverFile)
	require.FileExists(t, coverPath)

	var lbCreated, lbUpdated int64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT created_at, updated_at FROM library_books WHERE hash = ?`, res1.Hash).Scan(&lbCreated, &lbUpdated))
	require.Greater(t, lbCreated, int64(1_000_000_000_000))
	require.Greater(t, lbUpdated, int64(1_000_000_000_000))

	var bookCreated, bookUpdated, bookSynced int64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT created_at, updated_at, synced_at FROM books WHERE user_id='u1' AND book_hash = ?`, res1.Hash).Scan(&bookCreated, &bookUpdated, &bookSynced))
	require.Greater(t, bookCreated, int64(1_000_000_000_000))
	require.Greater(t, bookUpdated, int64(1_000_000_000_000))
	require.Greater(t, bookSynced, int64(1_000_000_000_000))

	var ssChecked, ssUpdated int64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT last_checked_at, last_updated_at FROM serial_sources WHERE work_id = ?`, res1.WorkID).Scan(&ssChecked, &ssUpdated))
	require.Greater(t, ssChecked, int64(1_000_000_000_000))
	require.Greater(t, ssUpdated, int64(1_000_000_000_000))

	var stateShelf string
	var stateClock int64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT group_name, group_updated_at FROM user_work_states WHERE user_id='u1' AND work_id = ?`, res1.WorkID).Scan(&stateShelf, &stateClock))
	require.Equal(t, "玄幻/连载", stateShelf)
	require.Greater(t, stateClock, int64(1_000_000_000_000))

	libSvc, err := library.New(st, dataDir, 1<<30, false)
	require.NoError(t, err)
	shelf := "玄幻/连载"
	page, err := libSvc.List(ctx, "u1", library.ListQuery{Shelf: &shelf, Limit: 10})
	require.NoError(t, err)
	require.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	require.Equal(t, res1.Hash, page.Items[0].Hash)
	require.Greater(t, page.Items[0].AddedAt.UnixMilli(), int64(1_000_000_000_000))

	// Timestamp ordering across works must use millisecond clock values (not 1970-relative seconds).
	time.Sleep(5 * time.Millisecond)
	resNewer, err := svc.IngestBook(ctx, serial.IngestInput{
		UserID:   "u1",
		Shelf:    shelf,
		SourceID: "src",
		Title:    "时序连载二",
		Author:   "作者乙",
		Format:   "EPUB",
		Chapters: []serial.ChapterInput{{Index: 0, Title: "第一章", URL: "https://example/new/1", Content: "正文"}},
	})
	require.NoError(t, err)
	ordered, err := libSvc.List(ctx, "u1", library.ListQuery{Q: "时序连载", Sort: "added", Desc: true, Limit: 10})
	require.NoError(t, err)
	require.Equal(t, 2, ordered.Total)
	require.Len(t, ordered.Items, 2)
	require.Equal(t, resNewer.WorkID, *ordered.Items[0].WorkId, "newer millisecond work must sort first")
	require.Equal(t, res1.WorkID, *ordered.Items[1].WorkId)

	// Seed references that must migrate on version switch.
	_, err = st.W.ExecContext(ctx, `UPDATE user_work_states SET progress = '[1,10]', progress_book_hash = ?, last_read_at = ? WHERE user_id='u1' AND work_id = ?`, res1.Hash, now, res1.WorkID)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `INSERT INTO kosync_links (user_id, document, book_hash) VALUES ('u1', 'doc-1', ?)`, res1.Hash)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `INSERT INTO stat_books (user_id, book_hash, title, authors, updated_at) VALUES ('u1', ?, '时序连载', '作者甲', ?)`, res1.Hash, now)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `INSERT INTO stat_pages (user_id, book_hash, page, start_time, duration, total_pages, updated_at) VALUES ('u1', ?, 1, 100, 20, 10, ?)`, res1.Hash, now)
	require.NoError(t, err)

	res2, err := svc.AppendChapters(ctx, res1.WorkID, []serial.ChapterInput{
		{Index: 2, Title: "第三章", URL: "https://example/3", Content: "第三章正文"},
	}, nil, "")
	require.NoError(t, err)
	require.Greater(t, res2.Hash, "")
	require.NotEqual(t, res1.Hash, res2.Hash)

	var verCreated int64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT created_at FROM book_versions WHERE work_id=? AND new_hash=?`, res1.WorkID, res2.Hash).Scan(&verCreated))
	require.Greater(t, verCreated, int64(1_000_000_000_000))

	var migratedStateHash string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT progress_book_hash FROM user_work_states WHERE user_id='u1' AND work_id = ?`, res1.WorkID).Scan(&migratedStateHash))
	require.Equal(t, res2.Hash, migratedStateHash)

	var linkedHash string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT book_hash FROM kosync_links WHERE user_id='u1' AND document='doc-1'`).Scan(&linkedHash))
	require.Equal(t, res2.Hash, linkedHash)

	var oldStatBooks, newStatBooks int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM stat_books WHERE book_hash = ?`, res1.Hash).Scan(&oldStatBooks))
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM stat_books WHERE book_hash = ?`, res2.Hash).Scan(&newStatBooks))
	require.Zero(t, oldStatBooks)
	require.Equal(t, 1, newStatBooks)

	var oldStatPages, newStatPages int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM stat_pages WHERE book_hash = ?`, res1.Hash).Scan(&oldStatPages))
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM stat_pages WHERE book_hash = ?`, res2.Hash).Scan(&newStatPages))
	require.Zero(t, oldStatPages)
	require.Equal(t, 1, newStatPages)
}

func TestSerialConcurrentAppendAndRebuildSameHashRollbackSafety(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	svc := serial.New(st, dataDir)
	initial := []serial.ChapterInput{
		{Index: 0, Title: "第一章", URL: "u1", Content: "正文一"},
		{Index: 1, Title: "第二章", URL: "u2", Content: "正文二"},
	}
	res1, err := svc.IngestBook(ctx, serial.IngestInput{
		SourceID: "src", Title: "并发连载", Author: "作者", Format: "EPUB", Chapters: initial,
	})
	require.NoError(t, err)

	// Deterministic rebuild of identical content restores the original hash without deleting the file.
	resSame, err := svc.RebuildAllChapters(ctx, res1.WorkID, initial, nil, "")
	require.NoError(t, err)
	require.Equal(t, res1.Hash, resSame.Hash)
	require.FileExists(t, res1.FilePath)
	var activeCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_books WHERE work_id=? AND superseded_at IS NULL`, res1.WorkID).Scan(&activeCount))
	require.Equal(t, 1, activeCount)

	// Rollback of the same-hash rebuild must not delete the pre-existing active file.
	svc.TestHookFailBeforeCommit = func() error { return errors.New("injected failure") }
	_, err = svc.RebuildAllChapters(ctx, res1.WorkID, initial, nil, "")
	require.Error(t, err)
	svc.TestHookFailBeforeCommit = nil
	require.FileExists(t, res1.FilePath)

	// Concurrent appends must serialize per work without losing chapters.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = svc.AppendChapters(ctx, res1.WorkID, []serial.ChapterInput{{
				Index:   100 + i,
				Title:   fmt.Sprintf("新增%d", i),
				URL:     fmt.Sprintf("https://example/%d", i),
				Content: fmt.Sprintf("新增正文%d", i),
			}}, nil, "")
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	var chapterCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT chapter_count FROM serial_sources WHERE work_id=?`, res1.WorkID).Scan(&chapterCount))
	require.Equal(t, 4, chapterCount)
	var cachedCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM serial_chapters WHERE work_id=?`, res1.WorkID).Scan(&cachedCount))
	require.Equal(t, 4, cachedCount)
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_books WHERE work_id=? AND superseded_at IS NULL`, res1.WorkID).Scan(&activeCount))
	require.Equal(t, 1, activeCount)
}

// Re-importing a book after DELETE /api/v1/books/<hash> (works + library_books removed,
// books soft-deleted) must revive the tombstoned books row instead of hitting
// UNIQUE(user_id, book_hash) at packaging time.
func TestIngestBookRevivesSoftDeletedUserBook(t *testing.T) {
	ctx := context.Background()
	st, dataDir := openTestStore(t)
	svc := serial.New(st, dataDir)
	now := time.Now().UnixMilli()

	in := serial.IngestInput{
		UserID:      "u1",
		Shelf:       "玄幻",
		SourceID:    "src_uaa",
		BookURL:     "https://uaa.example/book/42",
		TocURL:      "https://uaa.example/toc/42",
		Title:       "深空彼岸",
		Author:      "辰东",
		Description: "浩瀚宇宙中的新篇章。",
		Format:      "EPUB",
		Chapters:    identicalChapters(5),
	}
	res1, err := svc.IngestBook(ctx, in)
	require.NoError(t, err)
	require.FileExists(t, res1.FilePath)

	// Simulate the DELETE /api/v1/books/<hash> handler.
	_, err = st.W.ExecContext(ctx, `DELETE FROM library_books WHERE hash = ?`, res1.Hash)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `DELETE FROM works WHERE id = ?`, res1.WorkID)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `UPDATE books SET deleted_at = ?, updated_at = ? WHERE user_id = 'u1' AND book_hash = ?`, now, now, res1.Hash)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(res1.FilePath))

	res2, err := svc.IngestBook(ctx, in)
	require.NoError(t, err, "re-import must not crash on the books UNIQUE tombstone")
	require.Equal(t, res1.Hash, res2.Hash, "identical chapters must reproduce the same content-addressed hash")
	require.NotEqual(t, res1.WorkID, res2.WorkID, "deleted work must be recreated")
	require.True(t, svc.IsSerialWork(ctx, res2.WorkID))
	require.FileExists(t, res2.FilePath)

	var deletedAt sql.NullInt64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT deleted_at FROM books WHERE user_id = 'u1' AND book_hash = ?`, res2.Hash).Scan(&deletedAt))
	require.False(t, deletedAt.Valid, "re-import must clear deleted_at on the tombstone")
	var bookRows int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM books WHERE user_id = 'u1' AND book_hash = ?`, res2.Hash).Scan(&bookRows))
	require.Equal(t, 1, bookRows, "revival must not duplicate the user book row")

	var count int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM works WHERE id = ?`, res2.WorkID).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_books WHERE hash = ? AND work_id = ?`, res2.Hash, res2.WorkID).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM serial_sources WHERE work_id = ?`, res2.WorkID).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM serial_chapters WHERE work_id = ?`, res2.WorkID).Scan(&count))
	require.Equal(t, 5, count)
}

// Importing identical bytes whose partialMD5 already exists in library_books (same user twice,
// or a second user) must reuse the existing work instead of violating library_books.hash.
func TestIngestBookIdempotentWhenLibraryBookAlreadyExists(t *testing.T) {
	ctx := context.Background()
	st, dataDir := openTestStore(t)
	svc := serial.New(st, dataDir)

	in := serial.IngestInput{
		UserID:      "u1",
		Shelf:       "玄幻",
		SourceID:    "src_uaa",
		BookURL:     "https://uaa.example/book/42",
		TocURL:      "https://uaa.example/toc/42",
		Title:       "深空彼岸",
		Author:      "辰东",
		Description: "浩瀚宇宙中的新篇章。",
		Format:      "EPUB",
		Chapters:    identicalChapters(5),
	}
	res1, err := svc.IngestBook(ctx, in)
	require.NoError(t, err)
	fileInfo, err := os.Stat(res1.FilePath)
	require.NoError(t, err)

	res2, err := svc.IngestBook(ctx, in)
	require.NoError(t, err, "duplicate import for the same user must not violate library_books.hash")
	require.Equal(t, res1.Hash, res2.Hash)
	require.Equal(t, res1.WorkID, res2.WorkID, "identical bytes must reuse the existing work")
	require.Equal(t, res1.MetaHash, res2.MetaHash, "reused work must keep the same meta_hash")

	in.UserID = "u2"
	res3, err := svc.IngestBook(ctx, in)
	require.NoError(t, err, "second user importing identical bytes must not violate library_books.hash")
	require.Equal(t, res1.Hash, res3.Hash)
	require.Equal(t, res1.WorkID, res3.WorkID)

	var count int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM works WHERE id = ?`, res1.WorkID).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_books WHERE hash = ?`, res1.Hash).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM serial_sources WHERE work_id = ?`, res1.WorkID).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM serial_chapters WHERE work_id = ?`, res1.WorkID).Scan(&count))
	require.Equal(t, 5, count)

	// Both users keep a live books row pointing at the single work file.
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM books WHERE book_hash = ? AND deleted_at IS NULL`, res1.Hash).Scan(&count))
	require.Equal(t, 2, count)

	// The pre-existing content-addressed file must remain intact.
	require.FileExists(t, res1.FilePath)
	after, err := os.Stat(res1.FilePath)
	require.NoError(t, err)
	require.Equal(t, fileInfo.Size(), after.Size())
}
