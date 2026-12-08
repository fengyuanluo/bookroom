package bangumi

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

func TestBangumiSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, userAgent, r.Header.Get("User-Agent"))
		assert.Equal(t, "Bearer bgm-opt-token", r.Header.Get("Authorization"))

		switch r.URL.Path {
		case "/v0/search/subjects":
			assert.Equal(t, http.MethodPost, r.Method)
			var req searchReq
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Equal(t, []int{1}, req.Filter.Type)
			assert.Equal(t, "狼与香辛料", req.Keyword)
			fmt.Fprint(w, `{"data":[{"id":870,"name":"狼と香辛料","name_cn":"狼与香辛料","platform":"小说","date":"2006-02-10","summary":"旅行商人","images":{"large":"https://lain.bgm.tv/pic/cover/l/870.jpg"},"tags":[{"name":"轻小说"},{"name":"轻小说"},{"name":"奇幻"}]}]}`)
		case "/v0/subjects/870":
			fmt.Fprint(w, `{"id":870,"name":"狼と香辛料","name_cn":"狼与香辛料","platform":"小说","summary":"旅行商人详情","images":{"large":"https://lain.bgm.tv/pic/cover/l/870.jpg"},"infobox":[{"key":"作者","value":"支倉凍砂"},{"key":"出版社","value":[{"k":"日文","v":"KADOKAWA"}]},{"key":"ISBN","value":"978-4-8402-3302-6"},{"key":"页数","value":"329页"},{"key":"发售日","value":"2006-02-25"}]}`)
		case "/v0/subjects/999":
			fmt.Fprint(w, `{"id":999,"name":"よつばと!","name_cn":"","platform":"漫画","date":"2003-08-27","infobox":[{"key":"作者","value":"あずまきよひこ"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(true, srv.URL, "bgm-opt-token")
	p.c.SetHTTPClient(srv.Client())
	ctx := context.Background()

	cands, err := p.Search(ctx, scrape.Query{Title: "狼与香辛料"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, "狼与香辛料", cands[0].Title)
	assert.Equal(t, "zh", cands[0].Language)
	assert.Equal(t, model.WorkTypePublished, cands[0].WorkType)
	assert.Equal(t, []string{"轻小说", "奇幻"}, cands[0].Tags)
	assert.Equal(t, "https://lain.bgm.tv/pic/cover/l/870.jpg", cands[0].CoverURL)

	full, err := p.Get(ctx, "870")
	require.NoError(t, err)
	assert.Equal(t, []string{"支倉凍砂"}, full.Authors)
	assert.Equal(t, "KADOKAWA", full.Publisher)
	assert.Equal(t, "9784840233026", full.ISBN)
	require.NotNil(t, full.PageCount)
	assert.Equal(t, 329, *full.PageCount)
	assert.Equal(t, "2006-02-25", full.Published)

	comic, err := p.Get(ctx, "999")
	require.NoError(t, err)
	assert.Equal(t, "よつばと!", comic.Title)
	assert.Equal(t, "ja", comic.Language)
	assert.Equal(t, model.WorkTypeComic, comic.WorkType)

	_, err = p.Get(ctx, "abc")
	assert.ErrorIs(t, err, scrape.ErrNotFound)

	for _, bad := range []string{"", ".", "..", "../1", "870?x=1", "+870"} {
		_, err = p.Get(ctx, bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}

func TestBangumiSecurityHardening(t *testing.T) {
	assert.False(t, descriptor.Capabilities.ISBN)
	for _, f := range descriptor.SettingsSchema {
		assert.NotEqual(t, "baseUrl", f.Key)
	}
	rp, ok := scrape.LookupRegistered("bangumi")
	require.True(t, ok)
	p, err := rp.Factory(scrape.RuntimeConfig{
		Settings: map[string]string{"baseUrl": "http://127.0.0.1:9999"},
	})
	require.NoError(t, err)
	assert.Equal(t, defaultBase, p.(*Provider).Base)
}
