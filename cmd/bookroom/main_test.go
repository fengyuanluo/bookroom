package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/library"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	runErr := fn()
	_ = w.Close()
	os.Stdout = orig
	<-done
	_ = r.Close()
	return buf.String(), runErr
}

func TestImportAndUserCommands(t *testing.T) {
	data := t.TempDir()
	t.Setenv("BOOKROOM_DATA_DIR", data)
	t.Setenv("BOOKROOM_SCRAPE_AUTO", "false")
	t.Setenv("BOOKROOM_PASSWORD", "readerpass1")
	require.NoError(t, run([]string{"user", "add", "-admin", "reader"}))
	require.Error(t, run([]string{"user", "add", "reader"}), "duplicate name")

	inbox := t.TempDir()
	testutil.WriteEPUB(t, inbox, "a.epub", testutil.EPUB{Title: "A", Author: "X"})
	require.NoError(t, os.MkdirAll(filepath.Join(inbox, "sub"), 0o755))
	testutil.WriteFile(t, filepath.Join(inbox, "sub"), "《书》作者.txt", []byte("正文"))
	testutil.WriteFile(t, inbox, "notes.docx", []byte("ignored"))
	testutil.WriteFile(t, inbox, ".hidden.epub", []byte("ignored"))
	out1, err := captureStdout(t, func() error {
		return run([]string{"import", "-user", "reader", "-shelf", "收件箱", inbox})
	})
	require.NoError(t, err)
	assert.Contains(t, out1, "imported 2 files (2 new works, 0 attached to existing works), already present 0, failed 0")

	out2, err := captureStdout(t, func() error {
		return run([]string{"import", inbox})
	})
	require.NoError(t, err, "a second import only finds existing books")
	assert.Contains(t, out2, "imported 0 files (0 new works, 0 attached to existing works), already present 2, failed 0")

	require.Error(t, run([]string{"import", "-shelf", "x", inbox}), "-shelf needs -user")
	require.Error(t, run([]string{"import", filepath.Join(inbox, "no-such-path")}), "non-existent path fails")

	st, err := store.Open(context.Background(), filepath.Join(data, "bookroom.db"))
	require.NoError(t, err)
	defer st.Close()
	books, err := st.Q.ListLibraryBooks(context.Background())
	require.NoError(t, err)
	require.Len(t, books, 2)
	u, err := st.Q.GetUserByLogin(context.Background(), "reader")
	require.NoError(t, err)
	for _, b := range books {
		row, err := st.Q.GetBook(context.Background(), db.GetBookParams{UserID: u.ID, BookHash: b.Hash})
		require.NoError(t, err)
		assert.Equal(t, "收件箱", *row.GroupName)
		assert.Equal(t, library.GroupID("收件箱"), *row.GroupID)
	}

	require.NoError(t, run([]string{"user", "passwd", "reader"}))
	require.NoError(t, run([]string{"user", "list"}))
	require.NoError(t, run([]string{"version"}))
	snap := filepath.Join(t.TempDir(), "snap.db")
	require.NoError(t, run([]string{"backup", snap}))
	copyStore, err := store.Open(context.Background(), snap)
	require.NoError(t, err)
	n, err := copyStore.Q.CountUsers(context.Background())
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	copyStore.Close()
	require.Error(t, run([]string{"backup", snap}), "an existing target is refused")
	require.Error(t, run([]string{"bogus"}))
}

func TestImportCommandFormatPriorityOrderAndWorkGrouping(t *testing.T) {
	data := t.TempDir()
	t.Setenv("BOOKROOM_DATA_DIR", data)
	t.Setenv("BOOKROOM_SCRAPE_AUTO", "false")
	t.Setenv("BOOKROOM_PASSWORD", "readerpass1")
	require.NoError(t, run([]string{"user", "add", "-admin", "reader"}))

	// Alphabetically `00_santi.txt` and `01_santi.pdf` walk BEFORE `99_santi.epub`,
	// so pre-sorting by CompareFormatPaths is what guarantees EPUB creates the work first
	// and is the sole Readest shelf representative materialized for `-user reader -shelf 科幻`.
	inbox := t.TempDir()
	txtPath := testutil.WriteFile(t, inbox, "00_《三体》作者：刘慈欣.txt", []byte("第一章 科学边界\n\n叶文洁看着落日。\n"))
	pdfPath := testutil.WriteFile(t, inbox, "01_《三体》作者：刘慈欣.pdf", []byte("%PDF-1.7\n1 0 obj<<>>endobj\n"))
	epubPath := testutil.WriteEPUB(t, inbox, "99_santi.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", ISBN: "9787536692930", Cover: true,
	})

	epubHash, _, err := library.PartialMD5File(epubPath)
	require.NoError(t, err)
	pdfHash, _, err := library.PartialMD5File(pdfPath)
	require.NoError(t, err)
	txtHash, _, err := library.PartialMD5File(txtPath)
	require.NoError(t, err)

	out, err := captureStdout(t, func() error {
		return run([]string{"import", "-user", "reader", "-shelf", "科幻", inbox})
	})
	require.NoError(t, err)
	assert.Contains(t, out, "imported 3 files (1 new works, 2 attached to existing works), already present 0, failed 0")
	// Verify EPUB was printed/ingested before PDF and TXT.
	epubIdx := bytes.Index([]byte(out), []byte(epubHash))
	pdfIdx := bytes.Index([]byte(out), []byte(pdfHash))
	txtIdx := bytes.Index([]byte(out), []byte(txtHash))
	require.True(t, epubIdx >= 0 && pdfIdx > epubIdx && txtIdx > pdfIdx, "expected EPUB -> PDF -> TXT order in output:\n%s", out)

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(data, "bookroom.db"))
	require.NoError(t, err)
	defer st.Close()

	u, err := st.Q.GetUserByLogin(ctx, "reader")
	require.NoError(t, err)

	pair, err := st.Q.GetLibraryBookWithWork(ctx, epubHash)
	require.NoError(t, err)
	assert.Equal(t, epubHash, pair.Work.PrimaryHash)

	files, err := st.Q.ListLibraryBooksByWork(ctx, pair.Work.ID)
	require.NoError(t, err)
	require.Len(t, files, 3)

	// Only the primary EPUB is materialized into Readest `books` on shelf "科幻"; secondary PDF/TXT are not duplicated.
	epubRow, err := st.Q.GetBook(ctx, db.GetBookParams{UserID: u.ID, BookHash: epubHash})
	require.NoError(t, err)
	require.NotNil(t, epubRow.GroupName)
	assert.Equal(t, "科幻", *epubRow.GroupName)

	_, err = st.Q.GetBook(ctx, db.GetBookParams{UserID: u.ID, BookHash: pdfHash})
	assert.True(t, store.IsNotFound(err), "secondary PDF must not materialize a duplicate Readest shelf card")
	_, err = st.Q.GetBook(ctx, db.GetBookParams{UserID: u.ID, BookHash: txtHash})
	assert.True(t, store.IsNotFound(err), "secondary TXT must not materialize a duplicate Readest shelf card")
}

func TestImportHiddenDirsDotRootSymlinksAndFailureExit(t *testing.T) {
	data := t.TempDir()
	t.Setenv("BOOKROOM_DATA_DIR", data)
	t.Setenv("BOOKROOM_SCRAPE_AUTO", "false")

	// 1 & 2. Hidden subdirectories (`.git/README.md`, `.Trash/ghost.epub`) are skipped via SkipDir,
	//        AND `bookroom import .` in the current working directory works cleanly!
	workDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, ".git"), 0o755))
	testutil.WriteFile(t, filepath.Join(workDir, ".git"), "README.md", []byte("# Git internal readme that must NOT be imported"))
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, ".Trash"), 0o755))
	testutil.WriteEPUB(t, filepath.Join(workDir, ".Trash"), "trashed.epub", testutil.EPUB{Title: "垃圾桶书", Author: "误入"})
	dotBook := testutil.WriteEPUB(t, workDir, "visible.epub", testutil.EPUB{Title: "当前目录可见书", Author: "正常作者"})
	dotHash, _, err := library.PartialMD5File(dotBook)
	require.NoError(t, err)

	t.Chdir(workDir)
	outDot, err := captureStdout(t, func() error {
		return run([]string{"import", "."})
	})
	require.NoError(t, err)
	assert.Contains(t, outDot, "imported 1 files (1 new works, 0 attached to existing works), already present 0, failed 0")

	// 3. Relative file symlink `sub/link.epub -> ../real.epub` AND top-level directory symlink `sym_inbox -> sub`
	//    copy dereferenced bytes into the library so the stored file is readable and NOT a broken symlink!
	outerDir := t.TempDir()
	realPath := testutil.WriteEPUB(t, outerDir, "real.epub", testutil.EPUB{
		Title: "软链真身", Author: "软链作者", Salt: "symlink-target",
	})
	realBytes, err := os.ReadFile(realPath)
	require.NoError(t, err)
	realHash, _, err := library.PartialMD5File(realPath)
	require.NoError(t, err)

	subDir := filepath.Join(outerDir, "sub")
	require.NoError(t, os.MkdirAll(subDir, 0o755))
	require.NoError(t, os.Symlink(filepath.Join("..", "real.epub"), filepath.Join(subDir, "link.epub")))

	symDirRoot := filepath.Join(t.TempDir(), "sym_inbox")
	require.NoError(t, os.Symlink(subDir, symDirRoot))

	outSym, err := captureStdout(t, func() error {
		return run([]string{"import", symDirRoot})
	})
	require.NoError(t, err)
	assert.Contains(t, outSym, "imported 1 files (1 new works, 0 attached to existing works), already present 0, failed 0")

	storedPath := filepath.Join(data, "library", realHash[:2], realHash, realHash+".epub")
	lst, err := os.Lstat(storedPath)
	require.NoError(t, err)
	assert.Zero(t, lst.Mode()&os.ModeSymlink, "library file must be a regular file, never a symlink")
	storedBytes, err := os.ReadFile(storedPath)
	require.NoError(t, err)
	assert.Equal(t, realBytes, storedBytes, "library file imported from relative symlink must be readable and match target bytes")

	// 4. Corrupt file causing `failed > 0` prints summary and returns non-nil error so CLI exits non-zero!
	badDir := t.TempDir()
	testutil.WriteFile(t, badDir, "corrupt.epub", []byte("not-a-valid-zip-or-epub"))
	testutil.WriteEPUB(t, badDir, "good.epub", testutil.EPUB{Title: "同批好书", Author: "好作者", Salt: "good-batch"})
	outFail, err := captureStdout(t, func() error {
		return run([]string{"import", badDir})
	})
	require.Error(t, err, "import with failed > 0 must return a non-nil error")
	assert.Contains(t, err.Error(), "1 file(s) failed to import")
	assert.Contains(t, outFail, "imported 1 files (1 new works, 0 attached to existing works), already present 0, failed 1")

	// Verify total library books count is 3 (`visible.epub`, `link.epub`, `good.epub`) — zero `.git/README.md` or `.Trash` leaks!
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(data, "bookroom.db"))
	require.NoError(t, err)
	defer st.Close()
	allBooks, err := st.Q.ListLibraryBooks(ctx)
	require.NoError(t, err)
	require.Len(t, allBooks, 3)
	var hashes []string
	for _, b := range allBooks {
		hashes = append(hashes, b.Hash)
	}
	assert.Contains(t, hashes, dotHash)
	assert.Contains(t, hashes, realHash)
}

func TestOpenConfiguresMemoryLimitAndRespectsEnvGOMEMLIMIT(t *testing.T) {
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	// 1. When unset and GOMEMLIMIT env is empty, open() configures a soft memory limit >= 128 MiB.
	debug.SetMemoryLimit(math.MaxInt64)
	t.Setenv("GOMEMLIMIT", "")
	t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
	t.Setenv("BOOKROOM_SCRAPE_AUTO", "false")
	a, err := open(context.Background())
	require.NoError(t, err)
	defer a.store.Close()
	assert.GreaterOrEqual(t, a.memLimitBytes, int64(128<<20))
	assert.Equal(t, a.memLimitBytes, debug.SetMemoryLimit(-1))

	// 2. When GOMEMLIMIT env is explicitly provided, open() must not override it.
	debug.SetMemoryLimit(math.MaxInt64)
	t.Setenv("GOMEMLIMIT", "512MiB")
	t.Setenv("BOOKROOM_DATA_DIR", t.TempDir())
	a2, err := open(context.Background())
	require.NoError(t, err)
	defer a2.store.Close()
	assert.Zero(t, a2.memLimitBytes)
	assert.Equal(t, int64(math.MaxInt64), debug.SetMemoryLimit(-1))
}

func TestRunDueRuleSubTickBackoffAndCacheInvalidation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "sched.db"))
	require.NoError(t, err)
	defer st.Close()

	repo := legado.NewRepo(st, nil)
	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:           "Auto Sub",
		URL:            "https://sub.example.com/list.json",
		AutoUpdate:     true,
		UpdateInterval: 60,
	})
	require.NoError(t, err)

	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var fetchCalls int
	var cacheInvalidations int
	shouldFail := true

	fetchFn := func(ctx context.Context, s legado.RuleSub) (legado.RuleSubFetchResult, error) {
		fetchCalls++
		if shouldFail {
			return legado.RuleSubFetchResult{}, errors.New("upstream 502")
		}
		return legado.RuleSubFetchResult{
			Raw:  []byte(`[{"bookSourceName":"OK","bookSourceUrl":"https://ok.example.com","bookSourceType":0,"enabled":true}]`),
			ETag: `"v1"`,
		}, nil
	}

	t0 := time.Now().Unix()
	a.runDueRuleSubTick(ctx, t0, repo, fetchFn, func() { cacheInvalidations++ })
	require.Equal(t, 1, fetchCalls)
	require.Equal(t, 0, cacheInvalidations)

	// Next tick 10 minutes later MUST NOT retry immediately while backoff is active.
	shouldFail = false
	a.runDueRuleSubTick(ctx, t0+600, repo, fetchFn, func() { cacheInvalidations++ })
	require.Equal(t, 1, fetchCalls, "10-minute tick must skip RuleSub still inside failure backoff window")

	// Once backoff expires (+25 minutes), tick runs, succeeds, and invalidates discover kinds cache.
	a.runDueRuleSubTick(ctx, t0+1500, repo, fetchFn, func() { cacheInvalidations++ })
	require.Equal(t, 2, fetchCalls)
	require.Equal(t, 1, cacheInvalidations, "successful RuleSub auto-update must invalidate discover kinds cache")

	// Unused import guard check via sub assertion:
	subs, err := repo.ListRuleSubs(ctx)
	require.NoError(t, err)
	require.Len(t, subs, 1)
	require.Equal(t, sub.ID, subs[0].ID)
	require.Equal(t, 0, subs[0].FailCount)
}

func TestSourceStateQueueCoalescesAndFlushesOnClose(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state-queue.db"))
	require.NoError(t, err)
	defer st.Close()
	repo := legado.NewRepo(st, nil)
	src, err := repo.UpsertSource(ctx, legado.BookSource{
		BookSourceName: "Queue Source",
		BookSourceURL:  "https://queue.example.com",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
	}, false)
	require.NoError(t, err)

	q := newSourceStateQueue(repo, slog.New(slog.NewTextHandler(io.Discard, nil)))
	q.Enqueue(ctx, src.SourceID, legado.SourceState{
		Cookies:   map[string]string{"queue.example.com": "a=1", "old.example.com": "x=1"},
		Variables: map[string]string{"k1": "v1", "k2": "old"},
	})
	q.Enqueue(ctx, src.SourceID, legado.SourceState{
		DeletedCookies:   []string{"old.example.com"},
		Cookies:          map[string]string{"queue.example.com": "a=1; b=2"},
		DeletedVariables: []string{"k2"},
		Variables:        map[string]string{"k3": "v3"},
	})
	q.Close()

	reloaded, err := repo.GetSource(ctx, src.SourceID)
	require.NoError(t, err)
	require.Equal(t, "a=1; b=2", reloaded.Cookies["queue.example.com"])
	require.NotContains(t, reloaded.Cookies, "old.example.com")
	require.Equal(t, "v1", reloaded.Variables["k1"])
	require.NotContains(t, reloaded.Variables, "k2")
	require.Equal(t, "v3", reloaded.Variables["k3"])
}
