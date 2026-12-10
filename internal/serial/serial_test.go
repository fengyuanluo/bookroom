package serial_test

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/packager"
	"bookroom/internal/serial"
	"bookroom/internal/store"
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
	now := time.Now().Unix()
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
