package mangaupdates

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/scrape"
)

func TestMangaUpdatesSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/series/search":
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "Berserk", body["search"])
			fmt.Fprint(w, `{"results":[{"record":{"series_id":51239621230,"title":"Berserk","url":"https://www.mangaupdates.com/series/njeqwry/berserk","description":"<p>Black Swordsman</p>","type":"Manga","year":"1989","image":{"url":{"original":"https://cdn.mangaupdates.com/image/i501230.png"}},"genres":[{"genre":"Action"},{"genre":"Seinen"}]}}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/series/51239621230":
			fmt.Fprint(w, `{"series_id":51239621230,"title":"Berserk","url":"https://www.mangaupdates.com/series/njeqwry/berserk","type":"Novel","year":"1989","authors":[{"name":"MIURA Kentaro","type":"Author"},{"name":"MIURA Kentaro","type":"Artist"}],"publishers":[{"publisher_name":"Hakusensha","type":"Original"},{"publisher_name":"Dark Horse","type":"English"}],"genres":[{"genre":"Action"}],"categories":[{"category":"Tragic Past"}],"image":{"url":{"thumb":"https://cdn.mangaupdates.com/thumb.png"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(true)
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "Berserk"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, "51239621230", cands[0].ProviderID)
	assert.Equal(t, "Black Swordsman", cands[0].Description)
	assert.Equal(t, "1989", cands[0].Published)
	assert.Equal(t, model.WorkTypeComic, cands[0].WorkType)

	got, err := p.Get(context.Background(), "51239621230")
	require.NoError(t, err)
	assert.Equal(t, []string{"MIURA Kentaro"}, got.Authors)
	assert.Equal(t, "Dark Horse", got.Publisher)
	assert.Equal(t, []string{"Action", "Tragic Past"}, got.Tags)
	assert.Equal(t, "https://cdn.mangaupdates.com/thumb.png", got.CoverURL)
	assert.Equal(t, model.WorkTypePublished, got.WorkType)

	for _, bad := range []string{"", ".", "..", "a/b", "id?x=1"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
