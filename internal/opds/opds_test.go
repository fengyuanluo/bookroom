package opds

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/library"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
	"bookroom/internal/testutil"
)

func TestBooksFeedWorkIDMultiAcquisitionLinksAndDuplicateFormatTitles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "opds.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)

	ep1 := testutil.WriteEPUB(t, dir, "Dune-standard.epub", testutil.EPUB{
		Title: "Dune", Author: "Frank Herbert", Cover: true,
	})
	b1, _, err := lib.IngestFile(ctx, ep1, library.IngestOptions{})
	require.NoError(t, err)
	require.NotNil(t, b1.WorkId)
	workID := *b1.WorkId

	ep2 := testutil.WriteEPUB(t, dir, "Dune-illustrated.epub", testutil.EPUB{
		Title: "Dune", Author: "Frank Herbert", Salt: "illustrated",
	})
	b2, _, err := lib.IngestFile(ctx, ep2, library.IngestOptions{WorkID: workID})
	require.NoError(t, err)

	txt := testutil.WriteFile(t, dir, "Dune.txt", []byte("A beginning is the time for taking the most delicate care."))
	bt, _, err := lib.IngestFile(ctx, txt, library.IngestOptions{WorkID: workID})
	require.NoError(t, err)

	cat := &Catalog{Lib: lib}
	out, err := cat.Books(ctx, "https://br.example", "", "Recently added", "new", "/opds/books?sort=added", BookQuery{Sort: "added"})
	require.NoError(t, err)

	var parsed struct {
		TotalResults int     `xml:"http://a9.com/-/spec/opensearch/1.1/ totalResults"`
		Entries      []entry `xml:"entry"`
	}
	require.NoError(t, xml.Unmarshal(out.Body, &parsed))
	assert.Equal(t, 1, parsed.TotalResults, "OPDS feed must paginate by works, not files")
	require.Len(t, parsed.Entries, 1)

	ent := parsed.Entries[0]
	assert.Equal(t, "urn:bookroom:work:"+workID, ent.ID)

	var acq []link
	for _, l := range ent.Links {
		if l.Rel == "http://opds-spec.org/acquisition" {
			acq = append(acq, l)
		}
	}
	require.Len(t, acq, 3)

	// b2 was ingested second so it is the default primary EPUB, followed by b1 (EPUB), then bt (TXT).
	assert.Equal(t, "https://br.example/opds/books/"+b2.Hash+"/file", acq[0].Href)
	assert.Equal(t, "application/epub+zip", acq[0].Type)
	assert.Equal(t, b2.Size, acq[0].Length)
	assert.Equal(t, "EPUB — Dune-illustrated.epub", acq[0].Title)

	assert.Equal(t, "https://br.example/opds/books/"+b1.Hash+"/file", acq[1].Href)
	assert.Equal(t, "application/epub+zip", acq[1].Type)
	assert.Equal(t, b1.Size, acq[1].Length)
	assert.Equal(t, "EPUB — Dune-standard.epub", acq[1].Title)

	assert.Equal(t, "https://br.example/opds/books/"+bt.Hash+"/file", acq[2].Href)
	assert.Equal(t, "text/plain", acq[2].Type)
	assert.Equal(t, bt.Size, acq[2].Length)
	assert.Equal(t, "TXT", acq[2].Title, "single file of a format uses bare format title")

	// Pinning TXT as primary reorders acquisition links (TXT first) while entry <id> stays stable!
	_, err = lib.SetWorkPrimaryFile(ctx, "", workID, &bt.Hash)
	require.NoError(t, err)

	outPinned, err := cat.Books(ctx, "https://br.example", "", "Recently added", "new", "/opds/books?sort=added", BookQuery{Sort: "added"})
	require.NoError(t, err)
	var parsedPinned feed
	require.NoError(t, xml.Unmarshal(outPinned.Body, &parsedPinned))
	require.Len(t, parsedPinned.Entries, 1)
	assert.Equal(t, "urn:bookroom:work:"+workID, parsedPinned.Entries[0].ID, "entry ID must stay stable across primary file switches")
	assert.Equal(t, "https://br.example/opds/books/"+bt.Hash+"/file", parsedPinned.Entries[0].Links[0].Href)
}

func TestOPDSKeysetPaginationStableUnderConcurrentInserts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "opds-keyset.db"))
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
				ID: wid, PrimaryHash: hash, Title: fmt.Sprintf("Book %02d", i+1), Authors: `["Auth"]`,
				NormTitle: fmt.Sprintf("book%02d", i+1), NormAuthor: "auth", Tags: "[]", WorkType: "published",
				LockedFields: "[]", CreatedAt: ts, UpdatedAt: ts,
			}); err != nil {
				return err
			}
			if err := q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
				Hash: hash, WorkID: wid, Format: "EPUB", Size: 100, FileName: hash + ".epub",
				OriginalFilename: fmt.Sprintf("b%02d.epub", i+1), FilenameMd5: hash, CreatedAt: ts, UpdatedAt: ts,
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	cat := &Catalog{Lib: lib}
	p1Feed, err := cat.Books(ctx, "https://br.example", "", "Recently added", "new", "/opds/books?sort=added", BookQuery{Sort: "added", Page: 1})
	require.NoError(t, err)
	var p1 feed
	require.NoError(t, xml.Unmarshal(p1Feed.Body, &p1))
	require.Len(t, p1.Entries, 25)

	var nextHref string
	for _, l := range p1.Links {
		if l.Rel == "next" {
			nextHref = l.Href
		}
	}
	require.NotEmpty(t, nextHref)
	u, err := url.Parse(nextHref)
	require.NoError(t, err)
	assert.Equal(t, "2", u.Query().Get("page"))
	cursorParam := u.Query().Get("cursor")
	assert.NotEmpty(t, cursorParam, "rel=next must encode keyset cursor")

	// Insert a brand-new book at the top (newest created_at) between page 1 and page 2.
	newTS := baseTime + 50_000
	newWID := fmt.Sprintf("wk_%032x", 99)
	newHash := fmt.Sprintf("%032x", 99)
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertWork(ctx, db.InsertWorkParams{
			ID: newWID, PrimaryHash: newHash, Title: "Brand New Top", Authors: `["Auth"]`,
			NormTitle: "brandnewtop", NormAuthor: "auth", Tags: "[]", WorkType: "published",
			LockedFields: "[]", CreatedAt: newTS, UpdatedAt: newTS,
		}); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, db.InsertLibraryBookParams{
			Hash: newHash, WorkID: newWID, Format: "EPUB", Size: 100, FileName: newHash + ".epub",
			OriginalFilename: "new.epub", FilenameMd5: newHash, CreatedAt: newTS, UpdatedAt: newTS,
		})
	}))

	// Fetching page 2 via Page:2 (cached keyset cursor) OR explicit Cursor must NOT duplicate item #25!
	p2Feed, err := cat.Books(ctx, "https://br.example", "", "Recently added", "new", "/opds/books?sort=added", BookQuery{Sort: "added", Page: 2})
	require.NoError(t, err)
	var p2 feed
	require.NoError(t, xml.Unmarshal(p2Feed.Body, &p2))
	require.Len(t, p2.Entries, 5, "keyset page 2 must return remaining 5 original items without duplicating page 1's tail")

	seen := map[string]bool{}
	for _, e := range p1.Entries {
		seen[e.ID] = true
	}
	for _, e := range p2.Entries {
		assert.False(t, seen[e.ID], "page 2 entry %s duplicated from page 1", e.ID)
		seen[e.ID] = true
	}
	assert.Len(t, seen, 30)

	// Explicit cursor query on a fresh Catalog also works identically.
	freshCat := &Catalog{Lib: lib}
	p2CursorFeed, err := freshCat.Books(ctx, "https://br.example", "", "Recently added", "new", "/opds/books?sort=added", BookQuery{Sort: "added", Page: 2, Cursor: cursorParam})
	require.NoError(t, err)
	var p2Cursor feed
	require.NoError(t, xml.Unmarshal(p2CursorFeed.Body, &p2Cursor))
	require.Len(t, p2Cursor.Entries, 5)
	assert.Equal(t, p2.Entries[0].ID, p2Cursor.Entries[0].ID)

	// Backward-compatible direct ?page=2 jump on a fresh Catalog without visiting page 1 works via offset fallback.
	jumpFeed, err := (&Catalog{Lib: lib}).Books(ctx, "https://br.example", "", "Recently added", "new", "/opds/books?sort=added", BookQuery{Sort: "added", Page: 2})
	require.NoError(t, err)
	var jump feed
	require.NoError(t, xml.Unmarshal(jumpFeed.Body, &jump))
	require.Len(t, jump.Entries, 6)
}

func TestOPDSCoverVersionAndDeepPageGuard(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "opds-cover.db"))
	require.NoError(t, err)
	defer st.Close()
	lib, err := library.New(st, dir, 64<<20, false)
	require.NoError(t, err)

	ep := testutil.WriteEPUB(t, dir, "cover.epub", testutil.EPUB{Title: "Covered", Author: "A", Cover: true})
	book, _, err := lib.IngestFile(ctx, ep, library.IngestOptions{})
	require.NoError(t, err)
	require.True(t, book.HasCover)
	require.NotNil(t, book.CoverHash)

	cat := &Catalog{Lib: lib}
	out, err := cat.Books(ctx, "https://br.example", "", "All", "all", "/opds/books?sort=added", BookQuery{Sort: "added"})
	require.NoError(t, err)
	var parsed feed
	require.NoError(t, xml.Unmarshal(out.Body, &parsed))
	require.Len(t, parsed.Entries, 1)
	var coverHref string
	for _, l := range parsed.Entries[0].Links {
		if l.Rel == "http://opds-spec.org/image" {
			coverHref = l.Href
		}
	}
	require.NotEmpty(t, coverHref)
	u, err := url.Parse(coverHref)
	require.NoError(t, err)
	assert.Equal(t, *book.CoverHash, u.Query().Get("v"))
	assert.True(t, strings.HasPrefix(coverHref, "https://br.example/opds/books/"+book.Hash+"/cover?v="))

	// Deep direct page jumps without a cached cursor must be rejected to avoid huge OFFSET scans.
	_, err = cat.Books(ctx, "https://br.example", "", "All", "all", "/opds/books?sort=added", BookQuery{Sort: "added", Page: 5000})
	ae, ok := apperr.As(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, ae.Status)
}
