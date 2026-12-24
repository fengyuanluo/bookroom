package serial

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/library"
	"bookroom/internal/store"
)

func openSerialAuditEnv(t *testing.T) (*store.Store, *Service, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "serial.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UnixMilli()
	_, err = st.W.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, is_admin, created_at, updated_at) VALUES ('u1', 'alice', 'x', 1, ?, ?), ('u2', 'bob', 'x', 0, ?, ?)`, now, now, now, now)
	require.NoError(t, err)
	return st, New(st, dir), dir
}

func makePseudoRandomBody(size int) string {
	var b strings.Builder
	b.Grow(size)
	var state uint64 = 0x9e3779b97f4a7c15
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 "
	for b.Len() < size {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		b.WriteByte(alphabet[state%uint64(len(alphabet))])
		if b.Len()%80 == 79 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func readEPUBZipEntry(t *testing.T, epubPath, name string) string {
	t.Helper()
	zr, err := zip.OpenReader(epubPath)
	require.NoError(t, err)
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			require.NoError(t, err)
			b, err := io.ReadAll(rc)
			_ = rc.Close()
			require.NoError(t, err)
			return string(b)
		}
	}
	t.Fatalf("entry %q not found in %s", name, epubPath)
	return ""
}

// V2-BONUS-01: AppendChapters & RebuildAllChapters must never fail with partial MD5 self-collision
// when chapter edits only fall inside partialMD5 sampling gaps (~33 KB EPUB + 7-byte short chapter).
func TestAudit_V2_BONUS_01_AppendAndRebuildAvoidPartialMD5SelfCollision(t *testing.T) {
	_, svc, _ := openSerialAuditEnv(t)
	ctx := context.Background()

	// 50 KB pseudo-random chapter 1 produces a ~33 KB EPUB whose tail sits inside partialMD5 gap [17408..65536].
	ch1Body := makePseudoRandomBody(50 * 1024)
	r1, err := svc.IngestBook(ctx, IngestInput{
		UserID:   "u1",
		SourceID: "src-bonus",
		BookURL:  "https://example.test/bonus",
		Title:    "Gap Collision Novel",
		Author:   "Author",
		Chapters: []ChapterInput{{Index: 0, Title: "Ch1", URL: "https://example.test/c1", Content: ch1Body}},
	})
	require.NoError(t, err)

	// Append a tiny 7-byte chapter: must produce a distinct hash and never fail with partial MD5 collision.
	r2, err := svc.AppendChapters(ctx, r1.WorkID, []ChapterInput{
		{Index: 1, Title: "Ch2", URL: "https://example.test/c2", Content: "v2 body"},
	}, nil, "")
	require.NoError(t, err)
	assert.NotEqual(t, r1.Hash, r2.Hash)
	assert.Equal(t, 2, r2.ChapterCount)

	// RebuildAllChapters with the SAME chapter count (2) and only a small edit in chapter 2 inside the gap
	// must also avoid partial MD5 self-collision via deterministic ContentTag fallback.
	r3, err := svc.RebuildAllChapters(ctx, r1.WorkID, []ChapterInput{
		{Index: 0, Title: "Ch1", URL: "https://example.test/c1", Content: ch1Body},
		{Index: 1, Title: "Ch2", URL: "https://example.test/c2", Content: "v3 body"},
	}, nil, "")
	require.NoError(t, err)
	assert.NotEqual(t, r2.Hash, r3.Hash)
	assert.Equal(t, 2, r3.ChapterCount)
}

func TestAudit_S5_01_CleanupCommittedWorkDeletesAllChildren(t *testing.T) {
	st, svc, dir := openSerialAuditEnv(t)
	ctx := context.Background()

	// Trigger a mid-batch serial_chapters failure after batch 1 commits so cleanupCommittedWork runs.
	_, err := st.W.ExecContext(ctx, `
CREATE TRIGGER fail_second_batch BEFORE INSERT ON serial_chapters
WHEN NEW.chapter_idx = 215
BEGIN
  SELECT RAISE(ABORT, 'injected batch 2 failure');
END;`)
	require.NoError(t, err)

	chapters := make([]ChapterInput, 220)
	for i := range chapters {
		chapters[i] = ChapterInput{
			Index:   i,
			Title:   "Ch",
			URL:     "https://example.test/clean/ch",
			Content: "Chapter body content.",
		}
	}
	_, err = svc.IngestBook(ctx, IngestInput{
		UserID:   "u1",
		SourceID: "src-clean",
		BookURL:  "https://example.test/clean",
		Title:    "Cleanup Book",
		Author:   "Auth",
		Chapters: chapters,
	})
	require.Error(t, err)

	for _, table := range []string{"works", "library_books", "serial_sources", "serial_chapters"} {
		var cnt int
		require.NoError(t, st.R.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&cnt))
		assert.Equal(t, 0, cnt, "table %s must have 0 residual rows after cleanupCommittedWork", table)
	}
	matches, err := filepath.Glob(filepath.Join(dir, "books", "*", "*.epub"))
	require.NoError(t, err)
	assert.Empty(t, matches, "EPUB file must be removed after tx commit")
}

func TestAudit_S5_02_S5_04_S5_05_ReuseMigrateAndProjection(t *testing.T) {
	st, svc, dir := openSerialAuditEnv(t)
	ctx := context.Background()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)

	// S5-02a: Promoting a static EPUB via IngestBook populates serial_chapters matching chapter_count.
	ch1 := ChapterInput{Index: 0, Title: "Ch1", URL: "https://example.test/c1", Content: "Static promotion body"}
	tmpDir := t.TempDir()
	tmpSt, err := store.Open(ctx, filepath.Join(tmpDir, "gen.db"))
	require.NoError(t, err)
	defer tmpSt.Close()
	nowGen := time.Now().UnixMilli()
	_, err = tmpSt.W.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, is_admin, created_at, updated_at) VALUES ('u1', 'alice', 'x', 1, ?, ?)`, nowGen, nowGen)
	require.NoError(t, err)
	rTmp, err := New(tmpSt, tmpDir).IngestBook(ctx, IngestInput{
		UserID: "u1", SourceID: "src-tmp", BookURL: "https://example.test/tmp",
		Title: "Promo", Author: "Auth", Chapters: []ChapterInput{ch1},
	})
	require.NoError(t, err)
	rawEPUB, err := os.ReadFile(rTmp.FilePath)
	require.NoError(t, err)

	staticPath := filepath.Join(dir, "static.epub")
	require.NoError(t, os.WriteFile(staticPath, rawEPUB, 0o644))
	_, _, err = lib.IngestFile(ctx, staticPath, library.IngestOptions{})
	require.NoError(t, err)

	rPromo, err := svc.IngestBook(ctx, IngestInput{
		UserID: "u1", SourceID: "src-live", BookURL: "https://example.test/live",
		Title: "Promo", Author: "Auth", Chapters: []ChapterInput{ch1},
	})
	require.NoError(t, err)
	var ssCount, scCount int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT chapter_count FROM serial_sources WHERE work_id = ?`, rPromo.WorkID).Scan(&ssCount))
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM serial_chapters WHERE work_id = ?`, rPromo.WorkID).Scan(&scCount))
	assert.Equal(t, 1, ssCount)
	assert.Equal(t, ssCount, scCount)

	// S5-05: EnsureSerialUserProjection binds live primary_hash, 7-char group_id, non-NULL tags.
	rV2, err := svc.AppendChapters(ctx, rPromo.WorkID, []ChapterInput{
		{Index: 1, Title: "Ch2", URL: "https://example.test/c2", Content: "Chapter two"},
	}, nil, "")
	require.NoError(t, err)
	staleMatch := &ExistingSerialMatch{WorkID: rPromo.WorkID, BookHash: rPromo.Hash, Format: "EPUB", ChapterCount: 1, Title: "Old"}
	proj, err := svc.EnsureSerialUserProjection(ctx, staleMatch, "u2", "MyShelf")
	require.NoError(t, err)
	assert.Equal(t, rV2.Hash, proj.Hash)
	var gid, tags string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT group_id, tags FROM books WHERE user_id = 'u2' AND book_hash = ?`, rV2.Hash).Scan(&gid, &tags))
	assert.Len(t, gid, 7)
	assert.Equal(t, "[]", tags)

	// S5-04: v1 -> v2 -> v1 PK collision preserves newer reading_status/view_settings/note via LWW.
	now := time.Now().UnixMilli()
	_, err = st.W.ExecContext(ctx, `UPDATE books SET reading_status = 'finished', reading_status_updated_at = ? WHERE user_id = 'u1' AND book_hash = ?`, now+5000, rV2.Hash)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `UPDATE books SET reading_status = 'reading', reading_status_updated_at = ? WHERE user_id = 'u1' AND book_hash = ?`, now-5000, rPromo.Hash)
	require.NoError(t, err)

	rBack, err := svc.RebuildAllChapters(ctx, rPromo.WorkID, []ChapterInput{ch1}, nil, "")
	require.NoError(t, err)
	assert.Equal(t, rPromo.Hash, rBack.Hash)
	var status string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT reading_status FROM books WHERE user_id = 'u1' AND book_hash = ?`, rBack.Hash).Scan(&status))
	assert.Equal(t, "finished", status)
}

func TestAudit_S5_03_S5_09_S5_10_DraftsAndBRGZCap(t *testing.T) {
	_, svc, _ := openSerialAuditEnv(t)
	ctx := context.Background()

	// S5-09: oversized draft chapter rejected.
	err := svc.SaveDraftChapterBatch(ctx, "src", "https://example.test/b", []ChapterInput{
		{Index: 0, Title: "Big", URL: "https://example.test/c0", Content: strings.Repeat("a", MaxChapterBytes+1)},
	})
	assert.Error(t, err)

	// S5-09: negative chapter index rejected.
	err = svc.SaveDraftChapterBatch(ctx, "src", "https://example.test/b", []ChapterInput{
		{Index: -1, Title: "Neg", URL: "https://example.test/neg", Content: "ok"},
	})
	assert.Error(t, err)

	// S5-10: literal "BRGZ:" prefixed text round-trips intact through SaveDraftChapterBatch + LoadDraftChapters.
	literal := "BRGZ: this is literal chapter text"
	require.NoError(t, svc.SaveDraftChapterBatch(ctx, "src-lit", "https://example.test/lit", []ChapterInput{
		{Index: 0, Title: "Literal", URL: "https://example.test/lit0", Content: literal},
	}))
	loaded, err := svc.LoadDraftChapters(ctx, "src-lit", "https://example.test/lit")
	require.NoError(t, err)
	require.Contains(t, loaded, 0)
	assert.Equal(t, literal, loaded[0].Content)

	// S5-03: 7 MiB '"' chapter expands 5x under HTML escaping (~35 MiB XHTML) and still decompresses on AppendChapters.
	bigQuotes := strings.Repeat(`"`, 7<<20)
	r1, err := svc.IngestBook(ctx, IngestInput{
		UserID: "u1", SourceID: "src-q", BookURL: "https://example.test/q",
		Title: "Quotes", Author: "A",
		Chapters: []ChapterInput{{Index: 0, Title: "Ch1", URL: "https://example.test/q1", Content: bigQuotes}},
	})
	require.NoError(t, err)
	r2, err := svc.AppendChapters(ctx, r1.WorkID, []ChapterInput{
		{Index: 1, Title: "Ch2", URL: "https://example.test/q2", Content: "Normal chapter"},
	}, nil, "")
	require.NoError(t, err)
	assert.Equal(t, 2, r2.ChapterCount)
}

func TestAudit_S5_11_S5_19_AudiobookDedupPropagationAndValidation(t *testing.T) {
	st, svc, _ := openSerialAuditEnv(t)
	ctx := context.Background()

	chapters := []legado.Chapter{{Index: 0, Title: "Ep1", URL: "https://audio.example/1"}}
	var wg sync.WaitGroup
	workIDs := make([]string, 6)
	errs := make([]error, 6)
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := svc.IngestAudiobook(ctx, AudioIngestInput{
				UserID: "u1", SourceID: "aud-src", BookURL: "https://audio.example/book",
				Title: "Audio Novel", Author: "Narrator", Chapters: chapters,
			})
			workIDs[idx] = res.WorkID
			errs[idx] = err
		}(i)
	}
	wg.Wait()
	for i := range 6 {
		require.NoError(t, errs[i])
		assert.Equal(t, workIDs[0], workIDs[i], "concurrent IngestAudiobook must coalesce into a single work")
	}

	var beforeSync int64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT synced_at FROM books WHERE user_id = 'u1'`).Scan(&beforeSync))

	// Reuse update by u2 with extra chapter must bump u1's books.synced_at.
	_, err := svc.IngestAudiobook(ctx, AudioIngestInput{
		UserID: "u2", SourceID: "aud-src", BookURL: "https://audio.example/book",
		Title: "Audio Novel Updated", Author: "Narrator",
		Chapters: []legado.Chapter{
			{Index: 0, Title: "Ep1", URL: "https://audio.example/1"},
			{Index: 1, Title: "Ep2", URL: "https://audio.example/2"},
		},
	})
	require.NoError(t, err)
	var afterSync int64
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT synced_at FROM books WHERE user_id = 'u1'`).Scan(&afterSync))
	assert.Greater(t, afterSync, beforeSync)

	// S5-19: validation on UpdateAudiobookTOC / SwitchAudiobookSource.
	_, err = svc.UpdateAudiobookTOC(ctx, workIDs[0], chapters, "", "https://audio.example/book", "")
	assert.Error(t, err)
	err = svc.SwitchAudiobookSource(ctx, workIDs[0], "aud-src", "", "", chapters)
	assert.Error(t, err)

	// S5-19: CompressStockChapters skips empty audiobook blobs and rejects concurrent re-entry.
	rep, err := svc.CompressStockChapters(ctx, true, false)
	require.NoError(t, err)
	assert.Equal(t, 0, rep.PlaintextBefore, "empty audiobook clean_xhtml blobs must not be counted as plaintext")
	svc.repairRunning.Store(true)
	_, err = svc.CompressStockChapters(ctx, true, false)
	svc.repairRunning.Store(false)
	assert.Error(t, err, "concurrent CompressStockChapters must be rejected")
}

func TestAudit_S3_08_S7_01_S5_13_S5_14_S5_17_S5_19_MiscGuards(t *testing.T) {
	st, svc, _ := openSerialAuditEnv(t)
	ctx := context.Background()

	// S3-08: prepareCoverFile leaves no .tmp-* files behind.
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var pngBuf bytes.Buffer
	require.NoError(t, png.Encode(&pngBuf, img))
	covFile, _, created, err := svc.prepareCoverFile("wk_"+strings.Repeat("a", 32), pngBuf.Bytes(), "image/png")
	require.NoError(t, err)
	require.True(t, created)
	entries, err := os.ReadDir(filepath.Dir(svc.coverPath(covFile)))
	require.NoError(t, err)
	for _, e := range entries {
		assert.NotContains(t, e.Name(), ".tmp-")
	}

	// S7-01: empty chapter body rejected.
	err = validateChapterInputs(ctx, []ChapterInput{{Index: 0, Title: "Empty", Content: "   \n\t  "}}, 0, 0)
	assert.Error(t, err)

	// S5-17: sanitizeFileName strips control chars and truncates valid UTF-8 cleanly.
	longUTF8 := strings.Repeat("中文", 100) + "\x00\x01\r\n"
	san := sanitizeFileName(longUTF8)
	assert.True(t, utf8.ValidString(san))
	assert.LessOrEqual(t, len(san), maxSanitizedNameBytes)
	assert.NotContains(t, san, "\x00")
	assert.NotContains(t, san, "\n")

	// S5-13 & S5-14: real metadata preserved in content.opf after AppendChapters, and group_name preserved when shelf="".
	r1, err := svc.IngestBook(ctx, IngestInput{
		UserID:     "u1",
		Shelf:      "KeepShelf",
		SourceID:   "src-meta",
		BookURL:    "https://example.test/meta",
		Title:      "Meta Novel",
		AuthorList: []string{"Alice", "Bob"},
		Language:   "en-US",
		Publisher:  "Acme Press",
		Published:  "2026-01-01",
		ISBN:       "978-0-13-110362-7",
		Chapters:   []ChapterInput{{Index: 0, Title: "Ch1", URL: "https://example.test/m1", Content: "First chapter"}},
	})
	require.NoError(t, err)

	r2, err := svc.AppendChapters(ctx, r1.WorkID, []ChapterInput{
		{Index: 1, Title: "Ch2", URL: "https://example.test/m2", Content: "Second chapter"},
	}, nil, "")
	require.NoError(t, err)

	opf := readEPUBZipEntry(t, r2.FilePath, "OEBPS/content.opf")
	assert.Contains(t, opf, "<dc:language>en</dc:language>")
	assert.Contains(t, opf, "<dc:creator>Alice</dc:creator>")
	assert.Contains(t, opf, "<dc:creator>Bob</dc:creator>")
	assert.Contains(t, opf, "<dc:publisher>Acme Press</dc:publisher>")
	assert.Contains(t, opf, "<dc:date>2026-01-01</dc:date>")
	assert.Contains(t, opf, "urn:isbn:9780131103627")

	// S5-14: re-ingesting same book with empty shelf must not blank out user_work_states.group_name.
	_, err = svc.IngestBook(ctx, IngestInput{
		UserID:   "u1",
		Shelf:    "",
		SourceID: "src-meta",
		BookURL:  "https://example.test/meta",
		Title:    "Meta Novel",
		Author:   "Alice, Bob",
		Chapters: []ChapterInput{
			{Index: 0, Title: "Ch1", URL: "https://example.test/m1", Content: "First chapter"},
			{Index: 1, Title: "Ch2", URL: "https://example.test/m2", Content: "Second chapter"},
		},
	})
	require.NoError(t, err)
	var groupName string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT group_name FROM user_work_states WHERE user_id = 'u1' AND work_id = ?`, r1.WorkID).Scan(&groupName))
	assert.Equal(t, "KeepShelf", groupName)

	// S5-19: FindSerialBySourceBook propagates non-ErrNoRows DB errors instead of returning (nil, nil).
	closedDir := t.TempDir()
	closedSt, err := store.Open(ctx, filepath.Join(closedDir, "closed.db"))
	require.NoError(t, err)
	closedSvc := New(closedSt, closedDir)
	require.NoError(t, closedSt.Close())
	_, err = closedSvc.FindSerialBySourceBook(ctx, "src", "https://example.test/x")
	assert.Error(t, err)
}
