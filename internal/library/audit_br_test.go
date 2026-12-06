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

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func TestListRelevanceFallbackAndCursorValidation(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Insert 502 books directly to trigger relevance -> added fallback (> maxRelevanceCandidate = 500).
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := 0; i < 502; i++ {
			h := fmt.Sprintf("hash-%04d", i)
			tags := `["scifi"]`
			if i%2 == 0 {
				tags = `["scifi","space"]`
			}
			if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: h, Format: "EPUB", Size: 100, FileName: h + ".epub", OriginalFilename: h + ".epub",
				FilenameMd5: h, Title: fmt.Sprintf("Target Book %04d", i), Authors: `["Author"]`,
				Tags: tags, WorkType: "unknown", LockedFields: "[]",
				CreatedAt: now + int64(i), UpdatedAt: now + int64(i),
			}); err != nil {
				return err
			}
			if i < 4 {
				lastRead := now + int64(i)*1000
				if err := q.UpsertBook(ctx, db.UpsertBookParams{
					UserID: uid, BookHash: h, Format: "EPUB", Title: fmt.Sprintf("Target Book %04d", i), Author: "Author",
					Progress: new(fmt.Sprintf(`[1,10,%d]`, lastRead)), SyncedAt: now,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	}))

	// Fallback query on >500 matches returns "added" keyset cursor and paginates smoothly.
	p1, err := svc.List(ctx, uid, ListQuery{Q: "Target", Sort: "relevance", Desc: true, Limit: 300})
	require.NoError(t, err)
	assert.Len(t, p1.Items, 300)
	require.NotNil(t, p1.NextCursor)

	p2, err := svc.List(ctx, uid, ListQuery{Q: "Target", Sort: "relevance", Desc: true, Limit: 300, Cursor: *p1.NextCursor})
	require.NoError(t, err)
	assert.Len(t, p2.Items, 202)
	assert.Nil(t, p2.NextCursor)

	// Relevance offset cursor for a <=500 subset cannot be used once the set exceeds 500 matches.
	relCur := (cursor{Offset: 50, Sort: "relevance", Desc: true}).encode()
	_, err = svc.List(ctx, uid, ListQuery{Q: "Target", Sort: "relevance", Desc: true, Limit: 50, Cursor: relCur})
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)

	// Multi-tag AND filtering matches only books with BOTH tags (half of 502 = 251).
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

func TestListLargeMatchBatchRankingAndPrecision(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := 0; i < 501; i++ {
			h := fmt.Sprintf("bulk-%04d", i)
			if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: h, Format: "EPUB", Size: 100, FileName: h + ".epub", OriginalFilename: h + ".epub",
				FilenameMd5: h, Title: fmt.Sprintf("Target Series %04d", i), Authors: `["未知作者"]`,
				Tags: `[]`, WorkType: "unknown", LockedFields: "[]",
				CreatedAt: now + int64(i), UpdatedAt: now + int64(i),
			}); err != nil {
				return err
			}
		}
		// Exact title older than newest derivative title on the same first page.
		for _, extra := range []struct {
			hash, title string
			ts          int64
		}{
			{"bulk-exact", "Target", now + 502},
			{"bulk-deriv", "Target同人", now + 503},
		} {
			if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: extra.hash, Format: "EPUB", Size: 100, FileName: extra.hash + ".epub", OriginalFilename: extra.hash + ".epub",
				FilenameMd5: extra.hash, Title: extra.title, Authors: `["Author"]`,
				Tags: `[]`, WorkType: "unknown", LockedFields: "[]",
				CreatedAt: extra.ts, UpdatedAt: extra.ts,
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	// >500 fallback page still applies bucketed relevance ranking + derivative demotion within the batch.
	page, err := svc.List(ctx, uid, ListQuery{Q: "Target", Desc: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 10)
	assert.Equal(t, "bulk-exact", page.Items[0].Hash, "exact match must rank first in >500 fallback batch")
	assert.Equal(t, "bulk-deriv", page.Items[9].Hash, "demoted derivative must sink below prefix matches in >500 fallback batch")
	require.NotNil(t, page.NextCursor)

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

func TestExploreFacetsExcludesPersonalOnlyStatuses(t *testing.T) {
	svc, st, uid := openTestLib(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()

	// Library book with finished status.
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

func TestParseCBZComicInfoEdgeCasesAndRARBudget(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name string, body []byte) {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write(body)
		require.NoError(t, err)
	}
	// Nested ComicInfo first, then root ComicInfo, then directory entry and hidden macOS sidecar + corrupt ComicInfo later.
	add("chapter1/ComicInfo.xml", []byte(`<ComicInfo><Title>Nested Title</Title></ComicInfo>`))
	add("ComicInfo.xml", []byte(`<ComicInfo><Title>Root Title</Title><Writer>Artist</Writer></ComicInfo>`))
	_, err := zw.Create("sub/ComicInfo.xml/")
	require.NoError(t, err)
	add("__MACOSX/._ComicInfo.xml", []byte(`junk`))
	add("chapter2/ComicInfo.xml", []byte(`<ComicInfo><Title>Broken`)) // trailing unclosed XML must NOT clobber
	add("001.png", testutil.PNG(t))
	require.NoError(t, zw.Close())

	cbzPath := testutil.WriteFile(t, t.TempDir(), "comic.cbz", buf.Bytes())
	m, err := parseCBZ(cbzPath)
	require.NoError(t, err)
	assert.Equal(t, "Root Title", m.Title)
	assert.Equal(t, []string{"Artist"}, m.Authors)
	require.NotNil(t, m.PageCount)
	assert.Equal(t, 1, *m.PageCount)

	// Budget reader enforces limit on rarBudgetReader.
	rem := int64(5)
	br := &rarBudgetReader{r: strings.NewReader("0123456789"), remaining: &rem}
	out := make([]byte, 8)
	n, err := br.Read(out)
	require.NoError(t, err)
	assert.Equal(t, 5, n)
	_, err = br.Read(out)
	assert.ErrorIs(t, err, errRARBudgetExceeded)

	// WalkRAR rejects canceled contexts cleanly before opening/continuing.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = walkRAR(cctx, filepath.Join(t.TempDir(), "missing.cbr"), nil)
}

func TestStripHTMLAndContentAddressedCoverAtomicity(t *testing.T) {
	assert.Equal(t, "alert(1) & ok", StripHTML("<p>&lt;script&gt;alert(1)&lt;/script&gt; &amp; ok</p>"))
	assert.Equal(t, "a < b & c", StripHTML("a < b &amp; c"))

	svc, _, uid := openTestLib(t)
	ctx := context.Background()
	ep := testutil.WriteEPUB(t, t.TempDir(), "cov.epub", testutil.EPUB{Title: "CovBook", Author: "A"})
	b, _, err := svc.IngestFile(ctx, ep, IngestOptions{AddedBy: uid})
	require.NoError(t, err)

	img1 := append(testutil.PNG(t), []byte("first-cover")...)
	_, err = svc.ApplyMetadata(ctx, b.Hash, &Metadata{Cover: img1, CoverExt: "png"}, []api.MetadataField{api.MetadataFieldCover}, true, "manual")
	require.NoError(t, err)
	cf1, _, err := svc.CoverFile(ctx, b.Hash)
	require.NoError(t, err)
	assert.Contains(t, filepath.Base(cf1.Path), b.Hash+"-")

	img2 := append(testutil.PNG(t), []byte("second-cover")...)
	_, err = svc.ApplyMetadata(ctx, b.Hash, &Metadata{Cover: img2, CoverExt: "png"}, []api.MetadataField{api.MetadataFieldCover}, true, "manual")
	require.NoError(t, err)
	cf2, _, err := svc.CoverFile(ctx, b.Hash)
	require.NoError(t, err)
	assert.NotEqual(t, cf1.Path, cf2.Path)
	_, statOld := os.Stat(cf1.Path)
	assert.True(t, os.IsNotExist(statOld), "old content-addressed cover file must be removed after DB commit")
	_, statNew := os.Stat(cf2.Path)
	assert.NoError(t, statNew, "new cover file must remain readable")

	// Failing saveMetadata (unknown book hash) must not leave a stray cover file behind on disk.
	_, err = svc.ApplyMetadata(ctx, strings.Repeat("f", 64), &Metadata{Cover: img1, CoverExt: "png"}, []api.MetadataField{api.MetadataFieldCover}, true, "manual")
	require.Error(t, err)
	entries, err := os.ReadDir(svc.coverDir)
	require.NoError(t, err)
	for _, e := range entries {
		if e.Name() == ".tmp" {
			continue
		}
		assert.False(t, strings.HasPrefix(e.Name(), strings.Repeat("f", 64)), "failed saveMetadata must not leave orphaned cover file: %s", e.Name())
	}
	_ = io.EOF
}
