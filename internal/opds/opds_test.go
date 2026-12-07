package opds

import (
	"context"
	"encoding/xml"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/store"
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
