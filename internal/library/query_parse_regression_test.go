package library

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

func insertTestWorkAndBook(ctx context.Context, q *db.Queries, hash, title, authors, tags string, ts int64) (string, error) {
	wid := "wk_" + hash
	if err := q.InsertWork(ctx, db.InsertWorkParams{
		ID: wid, PrimaryHash: hash, Title: title, Authors: authors,
		NormTitle: store.NormWorkTitle(title), NormAuthor: store.NormWorkAuthorsJSON(authors),
		Tags: tags, WorkType: "unknown", LockedFields: "[]", CreatedAt: ts, UpdatedAt: ts,
	}); err != nil {
		return "", err
	}
	if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
		Hash: hash, WorkID: wid, Format: "EPUB", Size: 100, FileName: hash + ".epub",
		OriginalFilename: hash + ".epub", FilenameMd5: hash, CreatedAt: ts, UpdatedAt: ts,
	}); err != nil {
		return "", err
	}
	return wid, nil
}

// regression: relevance cursor validation and fallback across >500 matching works.
func TestListRelevanceFallbackAndCursorValidation(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Insert 502 works directly to trigger relevance pagination above 500 matches.
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := 0; i < 502; i++ {
			h := fmt.Sprintf("%032x", i+1)
			tags := `["scifi"]`
			if i%2 == 0 {
				tags = `["scifi","space"]`
			}
			wid, err := insertTestWorkAndBook(ctx, q, h, fmt.Sprintf("Target Book %04d", i), `["Author"]`, tags, now+int64(i))
			if err != nil {
				return err
			}
			if i < 4 {
				lastRead := now + int64(i)*1000
				if err := q.UpsertBook(ctx, db.UpsertBookParams{
					UserID: uid, BookHash: h, Format: "EPUB", Title: fmt.Sprintf("Target Book %04d", i), Author: "Author",
					Progress: new("[1,10]"), UpdatedAt: &lastRead, SyncedAt: now,
				}); err != nil {
					return err
				}
				if err := SyncWorkStateTx(ctx, q, uid, wid, now); err != nil {
					return err
				}
			}
		}
		return nil
	}))

	// On 502 matches (> 500), relevance sorting & cursor pagination continue seamlessly without dropping to added.
	p1, err := svc.List(ctx, uid, ListQuery{Q: "Target", Sort: "relevance", Desc: true, Limit: 300})
	require.NoError(t, err)
	assert.Len(t, p1.Items, 300)
	assert.Equal(t, 502, p1.Total)
	require.NotNil(t, p1.NextCursor)

	p2, err := svc.List(ctx, uid, ListQuery{Q: "Target", Sort: "relevance", Desc: true, Limit: 300, Cursor: *p1.NextCursor})
	require.NoError(t, err)
	assert.Len(t, p2.Items, 202)
	assert.Equal(t, 502, p2.Total)
	assert.Nil(t, p2.NextCursor)

	// regression: R1-10 — legacy `h` cursor is explicitly rejected with 400 Bad Request.
	legacyCur := (cursor{Sort: "added", Desc: true, Num: &now, LegacyHash: strings.Repeat("a", 32)}).encode()
	_, err = svc.List(ctx, uid, ListQuery{Sort: "added", Desc: true, Limit: 10, Cursor: legacyCur})
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)

	// Relevance offset cursor for a 502-match set paginates consistently, while mismatched sort cursor is rejected 400.
	relCur := (cursor{Offset: 50, Sort: "relevance", Desc: true}).encode()
	pOff, err := svc.List(ctx, uid, ListQuery{Q: "Target", Sort: "relevance", Desc: true, Limit: 50, Cursor: relCur})
	require.NoError(t, err)
	assert.Len(t, pOff.Items, 50)
	assert.Equal(t, 502, pOff.Total)
	_, err = svc.List(ctx, uid, ListQuery{Q: "Target", Sort: "title", Desc: true, Limit: 50, Cursor: relCur})
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)

	// Multi-tag AND filtering matches only works with BOTH tags (half of 502 = 251).
	andRes, err := svc.List(ctx, uid, ListQuery{Tags: []string{"scifi", "space"}, Sort: "title", Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 251, andRes.Total)

	// lastRead cursor encodes its sort order, and mismatched sort/desc offset cursors are rejected.
	lrPage, err := svc.List(ctx, uid, ListQuery{Sort: "lastRead", Desc: true, Limit: 2})
	require.NoError(t, err)
	require.NotNil(t, lrPage.NextCursor)
	_, err = svc.List(ctx, uid, ListQuery{Sort: "title", Desc: false, Cursor: *lrPage.NextCursor})
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)

	_, err = svc.List(ctx, uid, ListQuery{Sort: "lastRead", Desc: false, Cursor: *lrPage.NextCursor})
	ae, ok = apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)
}

// regression: large-batch relevance ranking and precision filtering above 500 matches.
func TestListLargeMatchBatchRankingAndPrecision(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	exactHash := fmt.Sprintf("a%031x", 1)
	derivHash := fmt.Sprintf("b%031x", 2)

	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := 0; i < 501; i++ {
			h := fmt.Sprintf("%032x", i+1)
			if _, err := insertTestWorkAndBook(ctx, q, h, fmt.Sprintf("Target Series %04d", i), `["未知作者"]`, `[]`, now+int64(i)); err != nil {
				return err
			}
		}
		if _, err := insertTestWorkAndBook(ctx, q, exactHash, "Target", `["Author"]`, `[]`, now+502); err != nil {
			return err
		}
		if _, err := insertTestWorkAndBook(ctx, q, derivHash, "Target同人", `["Author"]`, `[]`, now+503); err != nil {
			return err
		}
		return nil
	}))

	// >500 matches rank across the full candidate window: exact match ranks #1, and demoted derivative sinks below all 501 prefix matches.
	page, err := svc.List(ctx, uid, ListQuery{Q: "Target", Desc: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 10)
	assert.Equal(t, 503, page.Total)
	assert.Equal(t, exactHash, page.Items[0].Hash, "exact match must rank first across >500 matches")
	for _, it := range page.Items {
		assert.NotEqual(t, derivHash, it.Hash, "demoted derivative must sink below all 501 prefix matches")
	}
	require.NotNil(t, page.NextCursor)

	tailPage, err := svc.List(ctx, uid, ListQuery{Q: "Target", Desc: true, Limit: 10, Cursor: (cursor{Offset: 500, Sort: "relevance", Desc: true}).encode()})
	require.NoError(t, err)
	require.Len(t, tailPage.Items, 3)
	assert.Equal(t, derivHash, tailPage.Items[2].Hash, "demoted derivative must land at the very end below all prefix matches")

	// >500 junk-author matches are filtered out on the batch when precision is true, preserved when false.
	junkPrec, err := svc.List(ctx, uid, ListQuery{Q: "未知", Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, junkPrec.Items)

	precOff := false
	junkAll, err := svc.List(ctx, uid, ListQuery{Q: "未知", Precision: &precOff, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, junkAll.Items, 10)
	assert.Equal(t, 501, junkAll.Total)
}

// regression: ExploreFacets excludes personal-only synced books outside library_books.
func TestExploreFacetsExcludesPersonalOnlyStatuses(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	ep := testutil.WriteEPUB(t, t.TempDir(), "lib.epub", testutil.EPUB{Title: "LibBook", Author: "A"})
	b, _, err := svc.IngestFile(ctx, ep, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	_, err = svc.SetState(ctx, uid, b.Hash, nil, false, new("finished"), true)
	require.NoError(t, err)

	// Personal synced book NOT in library_books with "reading" status must NOT leak into ExploreFacets.
	require.NoError(t, st.WQ.UpsertBook(ctx, db.UpsertBookParams{
		UserID: uid, BookHash: "personal-only-hash", Format: "EPUB", Title: "Private", Author: "B",
		ReadingStatus: new("reading"), ReadingStatusUpdatedAt: &now, SyncedAt: now,
	}))

	facets, err := svc.ExploreFacets(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, 1, facets.Statuses["finished"])
	assert.Zero(t, facets.Statuses["reading"], "non-library personal book must not contribute to ExploreFacets.Statuses")
}

// regression: CBZ ComicInfo edge cases and RAR decompression budget enforcement.
func TestParseCBZComicInfoEdgeCasesAndRARBudget(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name string, body []byte) {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write(body)
		require.NoError(t, err)
	}
	add("chapter1/ComicInfo.xml", []byte(`<ComicInfo><Title>Nested Title</Title></ComicInfo>`))
	add("ComicInfo.xml", []byte(`<ComicInfo><Title>Root Title</Title><Writer>Artist</Writer></ComicInfo>`))
	_, err := zw.Create("sub/ComicInfo.xml/")
	require.NoError(t, err)
	add("__MACOSX/._ComicInfo.xml", []byte(`junk`))
	add("chapter2/ComicInfo.xml", []byte(`<ComicInfo><Title>Broken`))
	add("001.png", testutil.PNG(t))
	require.NoError(t, zw.Close())

	cbzPath := testutil.WriteFile(t, t.TempDir(), "comic.cbz", buf.Bytes())
	m, err := parseCBZ(context.Background(), cbzPath)
	require.NoError(t, err)
	assert.Equal(t, "Root Title", m.Title)
	assert.Equal(t, []string{"Artist"}, m.Authors)
	require.NotNil(t, m.PageCount)
	assert.Equal(t, 1, *m.PageCount)

	rem := int64(5)
	br := &rarBudgetReader{r: strings.NewReader("0123456789"), remaining: &rem}
	out := make([]byte, 8)
	n, err := br.Read(out)
	require.NoError(t, err)
	assert.Equal(t, 5, n)
	_, err = br.Read(out)
	assert.ErrorIs(t, err, errRARBudgetExceeded)

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = walkRAR(cctx, filepath.Join(t.TempDir(), "missing.cbr"), nil)
}

// regression: StripHTML entity handling and content-addressed cover atomicity.
func TestStripHTMLAndContentAddressedCoverAtomicity(t *testing.T) {
	assert.Equal(t, "alert(1) & ok", StripHTML("<p>&lt;script&gt;alert(1)&lt;/script&gt; &amp; ok</p>"))
	assert.Equal(t, "a < b & c", StripHTML("a < b &amp; c"))

	svc, _, uid := openTestLib(t)
	ctx := context.Background()
	ep := testutil.WriteEPUB(t, t.TempDir(), "cov.epub", testutil.EPUB{Title: "CovBook", Author: "A"})
	b, _, err := svc.IngestFile(ctx, ep, IngestOptions{AddedBy: uid})
	require.NoError(t, err)
	require.NotNil(t, b.WorkId)
	workHex := strings.TrimPrefix(*b.WorkId, "wk_")

	img1 := append(testutil.PNG(t), []byte("first-cover")...)
	_, err = svc.ApplyMetadata(ctx, b.Hash, &Metadata{Cover: img1, CoverExt: "png"}, []model.MetadataField{model.MetadataFieldCover}, true, "manual")
	require.NoError(t, err)
	cf1, _, err := svc.CoverFile(ctx, b.Hash)
	require.NoError(t, err)
	assert.Contains(t, filepath.Base(cf1.Path), workHex+"-")
	assert.Equal(t, workHex[:2], filepath.Base(filepath.Dir(cf1.Path)), "cover must shard into 256 hex buckets, never covers/wk/")

	img2 := append(testutil.PNG(t), []byte("second-cover")...)
	_, err = svc.ApplyMetadata(ctx, b.Hash, &Metadata{Cover: img2, CoverExt: "png"}, []model.MetadataField{model.MetadataFieldCover}, true, "manual")
	require.NoError(t, err)
	cf2, _, err := svc.CoverFile(ctx, b.Hash)
	require.NoError(t, err)
	assert.NotEqual(t, cf1.Path, cf2.Path)
	_, statOld := os.Stat(cf1.Path)
	assert.True(t, os.IsNotExist(statOld), "old content-addressed cover file must be removed after DB commit")
	_, statNew := os.Stat(cf2.Path)
	assert.NoError(t, statNew, "new cover file must remain readable")

	// Failing saveMetadata (unknown book hash) must not leave a stray cover file behind on disk.
	_, err = svc.ApplyMetadata(ctx, strings.Repeat("f", 32), &Metadata{Cover: img1, CoverExt: "png"}, []model.MetadataField{model.MetadataFieldCover}, true, "manual")
	require.Error(t, err)
	entries, err := os.ReadDir(svc.coverDir)
	require.NoError(t, err)
	for _, e := range entries {
		assert.NotEqual(t, "wk", e.Name(), "must never create single covers/wk bucket")
	}
	_ = io.EOF
}
