package library

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fengyuanluo/bookroom-sdk/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/model"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func TestPartialMD5CollisionReturns409AndBackfillsExistingSHA256(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()

	// Both 3000-byte TXT files share identical [0, 2048) prefix and differ in [2048, 3000),
	// producing the exact same KOReader PartialMD5 while carrying different content.
	prefix := bytes.Repeat([]byte("A"), 2048)
	bookA := append(slicesClone(prefix), bytes.Repeat([]byte("B"), 952)...)
	bookB := append(slicesClone(prefix), bytes.Repeat([]byte("C"), 952)...)
	bookDiffSize := append(slicesClone(prefix), bytes.Repeat([]byte("D"), 500)...)

	sA := int64(len(bookA))
	hA, err := PartialMD5(bytes.NewReader(bookA), sA)
	require.NoError(t, err)
	hB, err := PartialMD5(bytes.NewReader(bookB), int64(len(bookB)))
	require.NoError(t, err)
	hC, err := PartialMD5(bytes.NewReader(bookDiffSize), int64(len(bookDiffSize)))
	require.NoError(t, err)
	require.Equal(t, hA, hB)
	require.Equal(t, hA, hC)

	gotA, created, err := svc.IngestReader(ctx, bytes.NewReader(bookA), "first.txt", IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, hA, gotA.Hash)
	require.NotNil(t, gotA.VerifiedPartialMd5)
	assert.Equal(t, hA, *gotA.VerifiedPartialMd5)
	require.NotNil(t, gotA.WorkKey)
	assert.NotEmpty(t, *gotA.WorkKey)

	sumA := sha256.Sum256(bookA)
	lb, err := st.Q.GetLibraryBook(ctx, hA)
	require.NoError(t, err)
	assert.Equal(t, hex.EncodeToString(sumA[:]), lb.FullSha256)
	assert.Equal(t, sA, lb.Size)

	// Re-ingesting exact same bytes succeeds idempotently (200 / created=false).
	dupA, createdDup, err := svc.IngestReader(ctx, bytes.NewReader(bookA), "first.txt", IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	assert.False(t, createdDup)
	assert.Equal(t, gotA.Hash, dupA.Hash)

	// Colliding PartialMD5 with same size but different [2048, 3000) bytes MUST return 409 Conflict.
	_, _, err = svc.IngestReader(ctx, bytes.NewReader(bookB), "colliding-same-size.txt", IngestOptions{AddedBy: uid})
	ae, ok := apperr.As(err)
	require.True(t, ok, "expected apperr on same-size collision, got %v", err)
	assert.Equal(t, http.StatusConflict, ae.Status)

	// Colliding PartialMD5 with different size MUST return 409 Conflict.
	_, _, err = svc.IngestReader(ctx, bytes.NewReader(bookDiffSize), "colliding-diff-size.txt", IngestOptions{AddedBy: uid})
	ae, ok = apperr.As(err)
	require.True(t, ok, "expected apperr on diff-size collision, got %v", err)
	assert.Equal(t, http.StatusConflict, ae.Status)

	// Original physical file on disk remains byte-for-byte intact.
	bf, err := svc.BookFile(ctx, hA)
	require.NoError(t, err)
	diskBytes, err := os.ReadFile(bf.Path)
	require.NoError(t, err)
	assert.Equal(t, bookA, diskBytes)

	// Simulate pre-00009 legacy row with empty full_sha256: backfill on disk + detect collision.
	_, err = st.W.ExecContext(ctx, `UPDATE library_books SET full_sha256 = '' WHERE hash = ?`, hA)
	require.NoError(t, err)

	_, _, err = svc.IngestReader(ctx, bytes.NewReader(bookB), "legacy-collision.txt", IngestOptions{AddedBy: uid})
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, ae.Status)

	lbBackfilled, err := st.Q.GetLibraryBook(ctx, hA)
	require.NoError(t, err)
	assert.Equal(t, hex.EncodeToString(sumA[:]), lbBackfilled.FullSha256, "legacy row full_sha256 must be backfilled from disk")
}

func TestWorkKeyVerifiedPartialMD5AndTraditionalChineseSearch(t *testing.T) {
	svc, _, uid := openTestLib(t)
	ctx := context.Background()
	dir := t.TempDir()

	ep := testutil.WriteEPUB(t, dir, "santi.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", ISBN: "9787536692930",
	})
	b, created, err := svc.IngestFile(ctx, ep, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	require.True(t, created)

	wantWK := protocol.ComputeWorkKey(protocol.WorkKeyInput{
		Title:   "三体",
		Authors: []string{"刘慈欣"},
		ISBN:    "9787536692930",
	})
	require.NotNil(t, b.WorkKey)
	assert.Equal(t, wantWK, *b.WorkKey)
	require.NotNil(t, b.VerifiedPartialMd5)
	assert.Equal(t, b.Hash, *b.VerifiedPartialMd5)

	// Traditional Chinese query ("三體") matches Simplified Chinese title ("三体") via SDK folding.
	tradPage, err := svc.List(ctx, uid, ListQuery{Q: "三體", Sort: "relevance", Limit: 10})
	require.NoError(t, err)
	require.Equal(t, 1, tradPage.Total)
	require.Len(t, tradPage.Items, 1)
	assert.Equal(t, b.Hash, tradPage.Items[0].Hash)
	require.NotNil(t, tradPage.Items[0].WorkKey)
	assert.Equal(t, wantWK, *tradPage.Items[0].WorkKey)
	require.NotNil(t, tradPage.Items[0].MatchTier)
	assert.Equal(t, 4, *tradPage.Items[0].MatchTier)

	// Hyphenated ISBN query matches canonical stored ISBN-13.
	isbnPage, err := svc.List(ctx, uid, ListQuery{Q: "978-7-5366-9293-0", Sort: "relevance", Limit: 10})
	require.NoError(t, err)
	require.Equal(t, 1, isbnPage.Total)
	assert.Equal(t, b.Hash, isbnPage.Items[0].Hash)
}

func TestRelevanceOver2000CliffAndPrecisionPaginationNoEmptyPages(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Insert oldest exact match "zq" at now-1000, followed by 2100 newer "zq filler NNNN" rows,
	// plus 25 "- dash" rows and 25 "未知作者" rows + 3 "未知世界" rows.
	exactHash := fmt.Sprintf("e%031x", 1)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if _, err := insertTestWorkAndBook(ctx, q, exactHash, "zq", `["Author"]`, `[]`, now-1000); err != nil {
			return err
		}
		for i := range 2100 {
			h := fmt.Sprintf("f%031x", i+1)
			if _, err := insertTestWorkAndBook(ctx, q, h, fmt.Sprintf("zq filler %04d", i), `["Author"]`, `[]`, now+int64(i)); err != nil {
				return err
			}
		}
		for i := range 25 {
			h := fmt.Sprintf("d%031x", i+1)
			if _, err := insertTestWorkAndBook(ctx, q, h, fmt.Sprintf("Book - dash %02d", i), `["Author"]`, `[]`, now+5000+int64(i)); err != nil {
				return err
			}
		}
		for i := range 25 {
			h := fmt.Sprintf("a%031x", i+1)
			if _, err := insertTestWorkAndBook(ctx, q, h, fmt.Sprintf("Filler %02d", i), `["未知作者"]`, `[]`, now+6000+int64(i)); err != nil {
				return err
			}
		}
		for i := range 3 {
			h := fmt.Sprintf("c%031x", i+1)
			if _, err := insertTestWorkAndBook(ctx, q, h, fmt.Sprintf("未知世界 %02d", i), `["作家"]`, `[]`, now+7000+int64(i)); err != nil {
				return err
			}
		}
		return nil
	}))

	// SRV-LIB-002: Even with >2000 SQL matches and oldest created_at, exact match "zq" ranks #1.
	zqPage, err := svc.List(ctx, uid, ListQuery{Q: "zq", Sort: "relevance", Limit: 10})
	require.NoError(t, err)
	require.Len(t, zqPage.Items, 10)
	assert.Equal(t, exactHash, zqPage.Items[0].Hash, "oldest exact match must rank first above 2100 filler matches")
	assert.Equal(t, 2000, zqPage.Total)

	// SRV-LIB-003/004: q="-" with sort=title and precision=true returns 0/[]/nil cursor immediately.
	dashPage, err := svc.List(ctx, uid, ListQuery{Q: "-", Sort: "title", Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, dashPage.Items)
	assert.Equal(t, 0, dashPage.Total)
	assert.Nil(t, dashPage.NextCursor)

	// SRV-LIB-003/004: q="未知" with sort=title and precision=true filters junk-author rows BEFORE paging,
	// producing non-empty pages with consistent Total=3 across every page.
	p1, err := svc.List(ctx, uid, ListQuery{Q: "未知", Sort: "title", Desc: false, Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, 3, p1.Total)
	require.Len(t, p1.Items, 2)
	require.NotNil(t, p1.NextCursor)

	p2, err := svc.List(ctx, uid, ListQuery{Q: "未知", Sort: "title", Desc: false, Limit: 2, Cursor: *p1.NextCursor})
	require.NoError(t, err)
	assert.Equal(t, 3, p2.Total)
	require.Len(t, p2.Items, 1)
	assert.Nil(t, p2.NextCursor)
}

func TestAuthorlessDuplicateScanWithoutAutoMerge(t *testing.T) {
	svc, _, uid := openTestLib(t)
	ctx := context.Background()

	// 3 authorless uploads with same title must stay 3 separate works on ingest,
	// yet appear together in ScanDuplicates preview.
	var workIDs []string
	for i := range 3 {
		content := []byte(fmt.Sprintf("authorless chapter %d\n\n%s", i, strings.Repeat("X", 2048)))
		b, created, err := svc.IngestReader(ctx, bytes.NewReader(content), "顺序同书.txt", IngestOptions{AddedBy: uid})
		require.NoError(t, err)
		require.True(t, created)
		require.NotNil(t, b.WorkId)
		workIDs = append(workIDs, *b.WorkId)
	}

	// Distinct series or volume must NOT cluster with the bare authorless group.
	for i, spec := range []struct {
		name, title, series string
	}{
		{"顺序同书 第2卷.txt", "顺序同书 第2卷", ""},
		{"顺序同书.txt", "顺序同书", "外传系列"},
	} {
		content := []byte(fmt.Sprintf("distinct %d %s %s\n\n%s", i, spec.title, spec.series, strings.Repeat("Y", 2048)))
		_, _, err := svc.IngestReader(ctx, bytes.NewReader(content), spec.name, IngestOptions{
			AddedBy:      uid,
			SeedMetadata: &Metadata{Title: spec.title, Series: spec.series},
		})
		require.NoError(t, err)
	}

	dups, err := svc.ScanDuplicates(ctx, uid, 50, "")
	require.NoError(t, err)
	require.Equal(t, 1, dups.Total)
	require.Len(t, dups.Items, 1)
	assert.Equal(t, model.ConfidenceMedium, dups.Items[0].Confidence)
	assert.True(t, strings.HasPrefix(dups.Items[0].Key, "ts:"))
	require.Len(t, dups.Items[0].Works, 3)

	var gotWorkIDs []string
	for _, w := range dups.Items[0].Works {
		require.NotNil(t, w.WorkId)
		gotWorkIDs = append(gotWorkIDs, *w.WorkId)
	}
	assert.ElementsMatch(t, workIDs, gotWorkIDs)
}

func TestValidateBookFileStrictEPUBAndScriptRejection(t *testing.T) {
	dir := t.TempDir()

	buildEPUB := func(name string, files map[string][]byte) string {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for k, v := range files {
			w, err := zw.Create(k)
			require.NoError(t, err)
			_, err = w.Write(v)
			require.NoError(t, err)
		}
		require.NoError(t, zw.Close())
		return testutil.WriteFile(t, dir, name, buf.Bytes())
	}

	const validContainer = `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`
	const validOPF = `<?xml version="1.0" encoding="UTF-8"?><package xmlns="http://www.idpf.org/opf" xmlns:dc="http://purl.org/dc/elements/1.1/" version="3.0"><metadata><dc:title>Safe</dc:title></metadata><manifest><item id="c1" href="c1.xhtml" media-type="application/xhtml+xml"/></manifest></package>`

	// Missing OPF referenced by container.xml -> rejected.
	missingOPF := buildEPUB("missing-opf.epub", map[string][]byte{
		"mimetype":               []byte("application/epub+zip"),
		"META-INF/container.xml": []byte(validContainer),
	})
	require.Error(t, ValidateBookFile(missingOPF, EPUB))

	// Script tag inside XHTML chapter -> rejected.
	scriptEPUB := buildEPUB("script.epub", map[string][]byte{
		"mimetype":               []byte("application/epub+zip"),
		"META-INF/container.xml": []byte(validContainer),
		"OEBPS/content.opf":      []byte(validOPF),
		"OEBPS/c1.xhtml":         []byte(`<html><body><script>alert(document.domain)</script></body></html>`),
	})
	require.Error(t, ValidateBookFile(scriptEPUB, EPUB))

	// Inline event handler inside XHTML -> rejected.
	eventEPUB := buildEPUB("event.epub", map[string][]byte{
		"mimetype":               []byte("application/epub+zip"),
		"META-INF/container.xml": []byte(validContainer),
		"OEBPS/content.opf":      []byte(validOPF),
		"OEBPS/c1.xhtml":         []byte(`<html><body><img src="x" onerror="alert(1)"/></body></html>`),
	})
	require.Error(t, ValidateBookFile(eventEPUB, EPUB))

	// Standalone JS entry -> rejected.
	jsEPUB := buildEPUB("js.epub", map[string][]byte{
		"mimetype":               []byte("application/epub+zip"),
		"META-INF/container.xml": []byte(validContainer),
		"OEBPS/content.opf":      []byte(validOPF),
		"OEBPS/payload.js":       []byte(`alert(1)`),
	})
	require.Error(t, ValidateBookFile(jsEPUB, EPUB))

	// Escaped prose "&lt;script&gt;" and benign attribute "ongoing='true'" -> accepted.
	safeEPUB := buildEPUB("safe.epub", map[string][]byte{
		"mimetype":               []byte("application/epub+zip"),
		"META-INF/container.xml": []byte(validContainer),
		"OEBPS/content.opf":      []byte(validOPF),
		"OEBPS/c1.xhtml":         []byte(`<html><body><p ongoing="true">Example &lt;script&gt;alert(1)&lt;/script&gt;</p></body></html>`),
	})
	require.NoError(t, ValidateBookFile(safeEPUB, EPUB))
}

func TestEnqueueScrapeJobPreservesAttemptsOnPendingAndFailed(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()

	b, _, err := svc.IngestReader(ctx, strings.NewReader("scrape attempts preservation test"), "test.txt", IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	require.NotNil(t, b.WorkId)
	wid := *b.WorkId
	now := time.Now().UnixMilli()

	// Seed job in pending with attempts=3, enqueue again -> attempts stays 3.
	require.NoError(t, st.WQ.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{WorkID: wid, NextRunAt: now, UpdatedAt: now}))
	require.NoError(t, st.WQ.UpdateScrapeJob(ctx, db.UpdateScrapeJobParams{
		WorkID: wid, Status: string(model.ScrapeJobPending), Attempts: 3, NextRunAt: now + 1000, LastError: "err3", UpdatedAt: now,
	}))
	require.NoError(t, st.WQ.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{WorkID: wid, NextRunAt: now + 2000, UpdatedAt: now + 2000}))
	job, err := st.Q.GetScrapeJob(ctx, wid)
	require.NoError(t, err)
	assert.Equal(t, int64(3), job.Attempts)

	// Mark job failed with attempts=5, enqueue again -> attempts stays 5 and last_error preserved.
	require.NoError(t, st.WQ.UpdateScrapeJob(ctx, db.UpdateScrapeJobParams{
		WorkID: wid, Status: string(model.ScrapeJobFailed), Attempts: 5, NextRunAt: now + 3000, LastError: "upstream 500", UpdatedAt: now + 3000,
	}))
	require.NoError(t, st.WQ.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{WorkID: wid, NextRunAt: now + 4000, UpdatedAt: now + 4000}))
	job, err = st.Q.GetScrapeJob(ctx, wid)
	require.NoError(t, err)
	assert.Equal(t, int64(5), job.Attempts)
	assert.Equal(t, "upstream 500", job.LastError)

	// Mark job done with attempts=2, enqueue again -> attempts resets to 0.
	require.NoError(t, st.WQ.UpdateScrapeJob(ctx, db.UpdateScrapeJobParams{
		WorkID: wid, Status: string(model.ScrapeJobDone), Attempts: 2, NextRunAt: now + 5000, LastError: "", UpdatedAt: now + 5000,
	}))
	require.NoError(t, st.WQ.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{WorkID: wid, NextRunAt: now + 6000, UpdatedAt: now + 6000}))
	job, err = st.Q.GetScrapeJob(ctx, wid)
	require.NoError(t, err)
	assert.Equal(t, int64(0), job.Attempts)
}

func slicesClone(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}
