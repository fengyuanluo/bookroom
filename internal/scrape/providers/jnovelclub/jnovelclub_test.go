package jnovelclub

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

func TestJNovelClubSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "json", r.URL.Query().Get("format"))
		switch r.URL.Path {
		case "/app/v2/series":
			assert.Equal(t, "World Peace", r.URL.Query().Get("query"))
			fmt.Fprint(w, `{"series":[{"id":"SER-APJWMMY","type":"NOVEL","title":"Putting a Price on World Peace","slug":"putting-a-price-on-world-peace","created":"2026-11-10T00:54:53Z","description":"Merchant saves the world.","tags":["magic","fantasy"],"cover":{"coverUrl":"https://cdn.j-novel.club/cover.jpg"}}]}`)
		case "/app/v2/series/SER-APJWMMY":
			fmt.Fprint(w, `{"id":"SER-APJWMMY","type":"MANGA","title":"Putting a Price on World Peace","slug":"putting-a-price-on-world-peace","created":"2026-11-10T00:54:53Z","description":"<p>Merchant</p>"}`)
		case "/app/v2/series/SER-APJWMMY/volumes":
			fmt.Fprint(w, `{"volumes":[{"id":"VOL-WKJCQQQ","title":"Volume 1","publishing":"2027-02-02T06:00:00Z","creators":[{"name":"Elijah Baldwin","role":"EDITOR"},{"name":"Daken","role":"AUTHOR"},{"name":"Kanase Bench","role":"ILLUSTRATOR"}]}]}`)
		case "/app/v2/volumes/VOL-WKJCQQQ":
			fmt.Fprint(w, `{"id":"VOL-WKJCQQQ","title":"Putting a Price on World Peace","number":1,"publishing":"2027-02-02T06:00:00Z","creators":[{"name":"Daken","role":"AUTHOR"}],"cover":{"coverUrl":"https://cdn.j-novel.club/vol1.jpg"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(true)
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "World Peace"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "jnovelclub", c.Provider)
	assert.Equal(t, "SER-APJWMMY", c.ProviderID)
	assert.Equal(t, "Putting a Price on World Peace", c.Title)
	assert.Equal(t, "2026-11-10", c.Published)
	assert.Equal(t, "J-Novel Club", c.Publisher)
	assert.Equal(t, "https://cdn.j-novel.club/cover.jpg", c.CoverURL)
	assert.Equal(t, model.WorkTypePublished, c.WorkType)

	gotSeries, err := p.Get(context.Background(), "SER-APJWMMY")
	require.NoError(t, err)
	assert.Equal(t, []string{"Daken", "Kanase Bench"}, gotSeries.Authors)
	assert.Equal(t, "2027-02-02", gotSeries.Published)
	assert.Equal(t, model.WorkTypeComic, gotSeries.WorkType)

	gotVol, err := p.Get(context.Background(), "VOL-WKJCQQQ")
	require.NoError(t, err)
	assert.Equal(t, "VOL-WKJCQQQ", gotVol.ProviderID)
	require.NotNil(t, gotVol.SeriesIndex)
	assert.Equal(t, 1.0, *gotVol.SeriesIndex)
	assert.Equal(t, []string{"Daken"}, gotVol.Authors)

	for _, bad := range []string{"", ".", "..", "a/b", "VOL-../1"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
