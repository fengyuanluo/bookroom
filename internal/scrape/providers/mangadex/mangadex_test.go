package mangadex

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

func TestMangaDexSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{"author", "artist", "cover_art"}, r.URL.Query()["includes[]"])
		switch r.URL.Path {
		case "/manga":
			assert.Equal(t, "Berserk", r.URL.Query().Get("title"))
			fmt.Fprint(w, `{"result":"ok","data":[{"id":"801513ba-uuid","attributes":{"title":{"ja-ro":"Berserk"},"altTitles":[{"zh":"烙印勇士"},{"en":"Berserk"}],"description":{"en":"Black Swordsman","zh":"黑色剑士"},"originalLanguage":"ja","year":1989,"tags":[{"attributes":{"name":{"en":"Action"}}},{"attributes":{"name":{"en":"Dark Fantasy"}}}]},"relationships":[{"type":"author","attributes":{"name":"Miura Kentarou"}},{"type":"artist","attributes":{"name":"Miura Kentarou"}},{"type":"cover_art","attributes":{"fileName":"cover123.jpg"}}]}]}`)
		case "/manga/801513ba-uuid":
			fmt.Fprint(w, `{"result":"ok","data":{"id":"801513ba-uuid","attributes":{"title":{"en":"Berserk"},"description":{"en":"<p>Desc</p>"},"originalLanguage":"ja","year":1989},"relationships":[{"type":"cover_art","attributes":{"fileName":"cover123.jpg"}}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(true)
	p.Base = srv.URL
	p.UploadsBase = "https://uploads.mangadex.org"
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "Berserk"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "mangadex", c.Provider)
	assert.Equal(t, "801513ba-uuid", c.ProviderID)
	assert.Equal(t, "烙印勇士", c.Title)
	assert.Equal(t, "黑色剑士", c.Description)
	assert.Equal(t, []string{"Miura Kentarou"}, c.Authors)
	assert.Equal(t, "1989", c.Published)
	assert.Equal(t, "ja", c.Language)
	assert.Equal(t, "https://uploads.mangadex.org/covers/801513ba-uuid/cover123.jpg", c.CoverURL)
	assert.Equal(t, []string{"Action", "Dark Fantasy"}, c.Tags)
	assert.Equal(t, model.WorkTypeComic, c.WorkType)

	got, err := p.Get(context.Background(), "801513ba-uuid")
	require.NoError(t, err)
	assert.Equal(t, "Berserk", got.Title)
	assert.Equal(t, "Desc", got.Description)

	for _, bad := range []string{"", ".", "..", "a/b", "id?x=1"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
