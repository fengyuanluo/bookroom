package mangabaka

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/scrape"
)

func TestMangaBakaSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/series/search":
			assert.Equal(t, "one piece", r.URL.Query().Get("q"))
			fmt.Fprint(w, `{"status":200,"data":[{"id":377,"canonical_url":"https://mangabaka.org/manga/377/ONE-PIECE","title":"ONE PIECE","authors":["Eiichirou Oda"],"artists":["Eiichirou Oda"],"description":"<p>Pirate adventure</p>","year":1997,"published":{"start_date":"1997-07-22"},"type":"manga","original_language":"ja","genres":["action","adventure"],"tags":["Pirates"],"cover":{"raw":{"url":"https://images.mangabaka.dev/cover.jpg"}}}]}`)
		case "/v1/series/377":
			fmt.Fprint(w, `{"status":200,"data":{"id":377,"title":"ONE PIECE","authors":["Eiichirou Oda"],"year":1997,"type":"light_novel","cover":{"x350":{"x1":"https://cdn.mangabaka.dev/x350.jpg"}}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(true)
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	ok, _ := p.Enabled()
	assert.True(t, ok)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "one piece"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "mangabaka", c.Provider)
	assert.Equal(t, "377", c.ProviderID)
	assert.Equal(t, "ONE PIECE", c.Title)
	assert.Equal(t, []string{"Eiichirou Oda"}, c.Authors)
	assert.Equal(t, "Pirate adventure", c.Description)
	assert.Equal(t, "1997-07-22", c.Published)
	assert.Equal(t, "ja", c.Language)
	assert.Equal(t, "https://images.mangabaka.dev/cover.jpg", c.CoverURL)
	assert.Equal(t, model.WorkTypeComic, c.WorkType)
	assert.Equal(t, []string{"action", "adventure", "Pirates"}, c.Tags)

	got, err := p.Get(context.Background(), "377")
	require.NoError(t, err)
	assert.Equal(t, "377", got.ProviderID)
	assert.Equal(t, "1997", got.Published)
	assert.Equal(t, "https://cdn.mangabaka.dev/x350.jpg", got.CoverURL)
	assert.Equal(t, model.WorkTypePublished, got.WorkType)

	_, err = p.Get(context.Background(), "999999")
	assert.ErrorIs(t, err, scrape.ErrNotFound)

	for _, bad := range []string{"", ".", "..", "a/b", "377?x=1"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
