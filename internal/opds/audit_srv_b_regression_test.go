package opds

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

func TestAudit_S4_02_S4_17_SelfNormalizationLRUAndSearchShelves(t *testing.T) {
	// normalizeSelfPath strips stale page/cursor params and disables cursor emission on /opds/search & /opds/shelves.
	cleanBooks, allowCursor := normalizeSelfPath("/opds/books?sort=added&cursor=stale&page=2")
	assert.Equal(t, "/opds/books?sort=added", cleanBooks)
	assert.True(t, allowCursor)

	cleanSearch, allowSearchCursor := normalizeSelfPath("/opds/search?q=dune&page=2&cursor=abc")
	assert.Equal(t, "/opds/search?q=dune", cleanSearch)
	assert.False(t, allowSearchCursor)

	cleanShelves, allowShelvesCursor := normalizeSelfPath("/opds/shelves/SciFi?page=3&cursor=xyz")
	assert.Equal(t, "/opds/shelves/SciFi", cleanShelves)
	assert.False(t, allowShelvesCursor)

	// S4-06 defense-in-depth: validateOPDSCursor rejects forged huge offset cursors.
	assert.Error(t, validateOPDSCursor(library.EncodeCursor(maxOPDSOffsetFallback+1)))
	assert.NoError(t, validateOPDSCursor(library.EncodeCursor(maxOPDSOffsetFallback)))

	// S4-17: LRU eviction preserves recently-used entries instead of clearing the entire cache.
	cat := &Catalog{}
	hotKey := pageKey{userID: "u1", feedID: "books", page: 1}
	cat.saveCursor(hotKey, "cur-hot")
	for i := 0; i < opdsCursorMaxItems; i++ {
		if i == opdsCursorMaxItems/2 {
			assert.Equal(t, "cur-hot", cat.lookupCursor(hotKey), "hot entry must stay cached and refresh LRU recency")
		}
		cat.saveCursor(pageKey{userID: "u1", feedID: "books", page: i + 2}, fmt.Sprintf("cur-%d", i))
	}
	assert.Equal(t, "cur-hot", cat.lookupCursor(hotKey), "LRU eviction must keep recently accessed entry alive")
	assert.LessOrEqual(t, len(cat.cursors), opdsCursorMaxItems)

	// End-to-end check: /opds/search & /opds/shelves feeds do not emit &cursor= links.
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "opds-audit.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)

	baseTime := time.Now().UnixMilli() - 100_000
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		for i := 0; i < 30; i++ {
			wid := fmt.Sprintf("wk_%032x", i+1)
			hash := fmt.Sprintf("%032x", i+1)
			ts := baseTime + int64(i*100)
			if err := q.InsertWork(ctx, db.InsertWorkParams{
				ID: wid, PrimaryHash: hash, Title: fmt.Sprintf("Dune %02d", i+1), Authors: `["Herbert"]`,
				NormTitle: fmt.Sprintf("dune%02d", i+1), NormAuthor: "herbert", Tags: "[]", WorkType: "published",
				LockedFields: "[]", CreatedAt: ts, UpdatedAt: ts,
			}); err != nil {
				return err
			}
			if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: hash, WorkID: wid, Format: "EPUB", Size: 100, FileName: hash + ".epub",
				OriginalFilename: fmt.Sprintf("dune%02d.epub", i+1), FilenameMd5: hash, CreatedAt: ts, UpdatedAt: ts,
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	cat = &Catalog{Lib: lib}
	out, err := cat.Books(ctx, "https://br.example", "", "Search", "search", "/opds/search?q=Dune", BookQuery{Q: "Dune"})
	require.NoError(t, err)
	var parsed feed
	require.NoError(t, xml.Unmarshal(out.Body, &parsed))
	for _, l := range parsed.Links {
		if l.Rel == "next" || l.Rel == "self" {
			u, perr := url.Parse(l.Href)
			require.NoError(t, perr)
			assert.Empty(t, u.Query().Get("cursor"), "rel=%s on /opds/search must omit cursor param: %s", l.Rel, l.Href)
		}
	}
}
