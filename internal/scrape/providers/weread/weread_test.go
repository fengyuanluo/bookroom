package weread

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

func TestWeReadEnabledRequiresToken(t *testing.T) {
	p := New(true, "", "")
	ok, reason := p.Enabled()
	assert.False(t, ok)
	assert.Contains(t, reason, "BOOKROOM_WEREAD_TOKEN")

	p2 := New(true, "", "wrk-secret-123")
	ok, _ = p2.Enabled()
	assert.True(t, ok)
}

func TestWeReadSearchFallbackAndGet(t *testing.T) {
	var scopes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/agent/gateway", r.URL.Path)
		assert.Equal(t, "Bearer wrk-secret-token", r.Header.Get("Authorization"))

		var req map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		switch req["api_name"] {
		case "/store/search":
			sc := int(req["scope"].(float64))
			scopes = append(scopes, sc)
			if sc == 10 && req["keyword"] == "诡秘之主" {
				fmt.Fprint(w, `{"errCode":0,"books":[]}`)
				return
			}
			if sc == 16 {
				fmt.Fprint(w, `{"errCode":0,"books":[{"bookId":"wn-1","title":"诡秘之主","author":"爱潜水的乌贼","intro":"<p>蒸汽与机械</p>","category":"玄幻","totalWords":4460000,"cover":"https://c/wn.jpg"}]}`)
				return
			}
			fmt.Fprint(w, `{"errCode":0,"books":[{"bookId":"pub-1","title":"三体","author":"刘慈欣","isbn":"978-7-5366-9293-0","publisher":"重庆出版社","publishTime":"2008-01-01 00:00:00","intro":"科幻经典","category":"科幻","cover":"https://c/3body.jpg"}]}`)
		case "/book/info":
			assert.Equal(t, "pub-1", req["bookId"])
			fmt.Fprint(w, `{"errCode":0,"data":{"bookId":"pub-1","title":"三体","author":"刘慈欣","isbn":"9787536692930","publisher":"重庆出版社","publishDate":"2008-01-01","intro":"地球往事","categories":["科幻","雨果奖"],"cover":"https://c/3body.jpg"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(true, srv.URL, "wrk-secret-token")
	p.c.SetHTTPClient(srv.Client())
	ctx := context.Background()

	// Published search (scope 10)
	cands, err := p.Search(ctx, scrape.Query{Title: "三体"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, model.WorkTypePublished, cands[0].WorkType)
	assert.Equal(t, "9787536692930", cands[0].ISBN)
	assert.Equal(t, "2008-01-01", cands[0].Published)
	assert.Equal(t, "zh", cands[0].Language)

	// Webnovel fallback (scope 10 empty -> scope 16)
	scopes = nil
	wn, err := p.Search(ctx, scrape.Query{Title: "诡秘之主"})
	require.NoError(t, err)
	assert.Equal(t, []int{10, 16}, scopes)
	require.Len(t, wn, 1)
	assert.Equal(t, model.WorkTypeWebnovel, wn[0].WorkType)
	require.NotNil(t, wn[0].Webnovel)
	assert.Equal(t, int64(4460000), *wn[0].Webnovel.WordCount)
	assert.Equal(t, "蒸汽与机械", wn[0].Description)

	// Get detail
	full, err := p.Get(ctx, "pub-1")
	require.NoError(t, err)
	assert.Equal(t, "地球往事", full.Description)
	assert.Equal(t, []string{"科幻", "雨果奖"}, full.Tags)
}

func TestWeReadRedactsTokenOnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, "invalid token wrk-top-secret-value")
	}))
	defer srv.Close()

	p := New(true, srv.URL, "  wrk-top-secret-value  ")
	p.c.SetHTTPClient(srv.Client())
	_, err := p.Get(context.Background(), "123")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "wrk-top-secret-value")
}

func TestWeReadNoBaseURLSetting(t *testing.T) {
	for _, f := range descriptor.SettingsSchema {
		assert.NotEqual(t, "baseUrl", f.Key)
	}
	rp, ok := scrape.LookupRegistered("weread")
	require.True(t, ok)
	p, err := rp.Factory(scrape.RuntimeConfig{
		Settings: map[string]string{"baseUrl": "http://127.0.0.1:9999"},
	})
	require.NoError(t, err)
	assert.Equal(t, defaultBase, p.(*Provider).Base)
}
