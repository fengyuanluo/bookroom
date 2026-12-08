package xiaoshuohub

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/scrape"
)

func xshServer(t *testing.T, remaining *int, calls *int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/authorization/token":
			user, pass, ok := r.BasicAuth()
			assert.True(t, ok && user == "app" && pass == "secret")
			body, _ := io.ReadAll(r.Body)
			assert.Equal(t, "grant_type=client_credentials", string(body))
			fmt.Fprint(w, `{"access_token":"T","token_type":"bearer","expires_in":172800}`)
			return
		}
		*calls++
		assert.Equal(t, "Bearer T", r.Header.Get("Authorization"))
		w.Header().Set("Ratelimit-Remaining", fmt.Sprint(*remaining))
		switch r.URL.Path {
		case "/v1/search":
			assert.Equal(t, "凡人修仙传", r.URL.Query().Get("q"))
			fmt.Fprint(w, `{"total":1,"page":1,"pages":1,"items":[{"id":549460,"title":"凡人修仙传",
				"title_html":"<mark>凡人修仙传</mark>","author":"忘语","category":"古典仙侠","status":"completed",
				"word_count":7183000,"intro_html":"已改编影视…","cover":"https://c/x.jpg"}]}`)
		case "/v1/works/549460":
			fmt.Fprint(w, `{"id":549460,"title":"凡人修仙传","author":"忘语","intro":"一个普通山村少年。",
				"cover":"https://c/x.jpg","genre":{"slug":"xianxia","name":"仙侠"},"category":{"site_name":"起点","names":["仙侠","古典仙侠"]},
				"tags":["凡人流","仙侠"],"status":"completed","word_count":7183000,"chapter_count":2451,"latest_chapter":"完本感言",
				"latest_update":"2016-01-06T00:00:00Z"}`)
		case "/v1/works/683164":
			fmt.Fprint(w, `{"id":683164,"title":"三体","author":"刘慈欣","intro":"地球往事。",
				"category":{"site_name":"出版","names":["科幻出版","科幻"]},
				"tags":["科幻","科幻出版"],"word_count":null,"chapter_count":null}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestXiaoshuohubTokenSearchTagsAndQuota(t *testing.T) {
	remaining, calls := 500, 0
	srv := xshServer(t, &remaining, &calls)
	defer srv.Close()
	x := New(true, srv.URL, "app", "secret")
	x.c.SetHTTPClient(srv.Client())
	x.c.SetRateLimit(50)
	ctx := context.Background()
	cands, err := x.Search(ctx, scrape.Query{Title: "凡人修仙传", Author: "忘语"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, model.WorkTypeWebnovel, cands[0].WorkType)
	assert.Equal(t, "已改编影视…", cands[0].Description)

	full, err := x.Get(ctx, "549460")
	require.NoError(t, err)
	assert.Equal(t, "一个普通山村少年。", full.Description)
	assert.Equal(t, []string{"凡人流", "仙侠", "古典仙侠"}, full.Tags, "tags must be deduplicated preserving order")
	require.NotNil(t, full.Webnovel)
	assert.Equal(t, int64(7183000), *full.Webnovel.WordCount)
	assert.Equal(t, 2451, *full.Webnovel.ChapterCount)
	assert.Equal(t, model.WebnovelStatusCompleted, *full.Webnovel.Status)

	// Published book with null word_count/chapter_count and "出版" category is classified as WorkTypePublished.
	pub, err := x.Get(ctx, "683164")
	require.NoError(t, err)
	assert.Equal(t, model.WorkTypePublished, pub.WorkType)
	assert.Nil(t, pub.Webnovel)
	assert.Equal(t, []string{"科幻", "科幻出版"}, pub.Tags)

	// Below the low-water mark returns *PauseError immediately so Service persists to SQLite, and subsequent calls fail fast.
	remaining = 3
	_, err = x.Get(ctx, "549460")
	var qe *scrape.PauseError
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, "xiaoshuohub", qe.Provider)
	before := calls
	_, err = x.Get(ctx, "549460")
	require.ErrorAs(t, err, &qe)
	assert.Equal(t, before, calls, "no request was sent while paused")

	// ResetPause (ClearPause) lifts the in-memory pause window.
	remaining = 200
	x.ResetPause()
	resumed, err := x.Get(ctx, "549460")
	require.NoError(t, err)
	assert.Equal(t, "凡人修仙传", resumed.Title)
	assert.Equal(t, before+1, calls)

	_, err = x.Get(ctx, "abc")
	assert.ErrorIs(t, err, scrape.ErrNotFound)

	for _, bad := range []string{"", ".", "..", "../549460", "+549460"} {
		_, err = x.Get(ctx, bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}

func TestXiaoshuohubRejectsEmptyToken(t *testing.T) {
	var tokenCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/authorization/token" {
			tokenCalls.Add(1)
			fmt.Fprint(w, `{"access_token":"","expires_in":3600}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	x := New(true, srv.URL, "app", "secret")
	x.c.SetHTTPClient(srv.Client())
	_, err := x.Search(context.Background(), scrape.Query{Title: "T"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty access_token")
	assert.Empty(t, x.token)
	assert.True(t, x.expires.IsZero())
	assert.Equal(t, int32(1), tokenCalls.Load())
}

func TestXiaoshuohubNoBaseURLAndTokenRedaction(t *testing.T) {
	for _, f := range descriptor.SettingsSchema {
		assert.NotEqual(t, "baseUrl", f.Key)
	}
	rp, ok := scrape.LookupRegistered("xiaoshuohub")
	require.True(t, ok)
	p, err := rp.Factory(scrape.RuntimeConfig{
		Settings: map[string]string{"baseUrl": "http://127.0.0.1:9999"},
	})
	require.NoError(t, err)
	assert.Equal(t, defaultBase, p.(*Provider).Base)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/authorization/token" {
			fmt.Fprint(w, `{"access_token":"runtime-secret-tok","expires_in":3600}`)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "upstream failed for token runtime-secret-tok")
	}))
	defer srv.Close()

	x := New(true, srv.URL, "app", "secret")
	x.c.SetHTTPClient(srv.Client())
	_, err = x.Search(context.Background(), scrape.Query{Title: "T"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "runtime-secret-tok")
}
