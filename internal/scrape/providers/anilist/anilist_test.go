package anilist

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

func TestAniListSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if q, ok := body.Variables["q"]; ok {
			assert.Equal(t, "Berserk", q)
			fmt.Fprint(w, `{"data":{"Page":{"media":[{"id":30002,"format":"MANGA","title":{"romaji":"Berserk","english":"Berserk","native":"ベルセルク"},"description":"Guts &amp; Puck<br><i>Notes</i>","startDate":{"year":1989,"month":8,"day":25},"genres":["Action","Fantasy"],"tags":[{"name":"Seinen"}],"coverImage":{"extraLarge":"https://s4.anilist.co/xl.jpg","large":"https://s4.anilist.co/l.jpg"},"staff":{"edges":[{"role":"Story & Art","node":{"name":{"full":"Kentarou Miura"}}},{"role":"Translator (Spanish)","node":{"name":{"full":"Marc Bernabé"}}}]},"siteUrl":"https://anilist.co/manga/30002"}]}}}`)
			return
		}
		assert.Equal(t, float64(30002), body.Variables["id"])
		fmt.Fprint(w, `{"data":{"Media":{"id":30002,"format":"NOVEL","title":{"romaji":"Overlord","english":"","native":"オーバーロード"},"startDate":{"year":2012},"coverImage":{"large":"https://s4.anilist.co/l.jpg"}}}}`)
	}))
	defer srv.Close()

	p := New(true)
	p.Endpoint = srv.URL
	p.c.SetHTTPClient(srv.Client())

	cands, err := p.Search(context.Background(), scrape.Query{Title: "Berserk"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "anilist", c.Provider)
	assert.Equal(t, "30002", c.ProviderID)
	assert.Equal(t, "Berserk", c.Title)
	assert.Equal(t, []string{"Kentarou Miura"}, c.Authors)
	assert.Equal(t, "Guts & Puck\nNotes", c.Description)
	assert.Equal(t, "1989-08-25", c.Published)
	assert.Equal(t, "https://s4.anilist.co/xl.jpg", c.CoverURL)
	assert.Equal(t, []string{"Action", "Fantasy", "Seinen"}, c.Tags)
	assert.Equal(t, model.WorkTypeComic, c.WorkType)

	got, err := p.Get(context.Background(), "30002")
	require.NoError(t, err)
	assert.Equal(t, "Overlord", got.Title)
	assert.Equal(t, "2012", got.Published)
	assert.Equal(t, model.WorkTypePublished, got.WorkType)
}
