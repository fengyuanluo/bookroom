package wikisource

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

func TestWikisourceRegistryAndDescriptor(t *testing.T) {
	rp, ok := scrape.LookupRegistered("wikisource")
	require.True(t, ok)
	assert.Equal(t, 320, rp.Descriptor.DefaultPriority)
	assert.False(t, rp.Descriptor.DefaultEnabled)
	assert.Equal(t, scrape.RiskCommunity, rp.Descriptor.RiskLevel)

	p, err := rp.Factory(scrape.RuntimeConfig{
		Settings: map[string]string{"language": "en"},
	})
	require.NoError(t, err)
	ws, ok := p.(*Provider)
	require.True(t, ok)
	assert.Equal(t, "en", ws.Language)
	assert.Equal(t, "https://en.wikisource.org/w/api.php", ws.Endpoint)
	enabled, _ := ws.Enabled()
	assert.False(t, enabled)

	for _, badLang := range []string{"x@169.254.169.254/latest/meta-data/?", "en/../../", "a", "en_US"} {
		_, err := rp.Factory(scrape.RuntimeConfig{
			Settings: map[string]string{"language": badLang},
		})
		assert.Error(t, err, "factory must reject invalid wikisource language %q", badLang)
	}
	fallback := New(true, "x@169.254.169.254")
	assert.Equal(t, "zh", fallback.Language)
}

func TestWikisourceSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, defaultUserAgent, r.Header.Get("User-Agent"))
		q := r.URL.Query()
		assert.Equal(t, "query", q.Get("action"))
		if q.Get("list") == "search" {
			if q.Get("srsearch") == "無簡介頁面" {
				fmt.Fprint(w, `{
					"query": {
						"search": [{"pageid": 8888, "title": "無簡介頁面", "snippet": "<b>搜尋</b>摘要降級"}]
					}
				}`)
				return
			}
			fmt.Fprint(w, `{
				"query": {
					"search": [{"pageid": 7683, "title": "紅樓夢", "snippet": "<span>清代</span>長篇小說"}]
				}
			}`)
			return
		}
		if q.Get("pageids") == "999999" {
			assert.Equal(t, "2", q.Get("formatversion"))
			fmt.Fprint(w, `{"query": {"pages": [{"pageid": 999999, "missing": true}]}}`)
			return
		}
		if q.Get("pageids") == "999998" {
			// Legacy formatversion=1 style string missing marker.
			fmt.Fprint(w, `{"query": {"pages": {"999998": {"pageid": 0, "missing": ""}}}}`)
			return
		}
		if q.Get("pageids") == "8888" {
			fmt.Fprint(w, `{"query": {"pages": [{"pageid": 8888, "title": "無簡介頁面", "extract": "", "pagelanguage": "zh"}]}}`)
			return
		}
		_, _ = w.Write([]byte(`{
			"query": {
				"pages": [
					{
						"pageid": 7683,
						"title": "紅樓夢",
						"extract": "中國古典四大名著之一。",
						"pagelanguage": "zh",
						"fullurl": "https://zh.wikisource.org/wiki/%E7%B4%85%E6%A8%93%E5%A4%A2",
						"categories": [
							{"title": "Category:50%"},
							{"title": "Category:清朝"},
							{"title": "Category:作者:曹雪芹"}
						]
					}
				]
			}
		}`))
	}))
	defer srv.Close()

	p := New(true, "zh")
	p.Endpoint = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "紅樓夢"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "wikisource", c.Provider)
	assert.Equal(t, "7683", c.ProviderID)
	assert.Equal(t, "紅樓夢", c.Title)
	assert.Equal(t, "中國古典四大名著之一。", c.Description)
	assert.Equal(t, []string{"曹雪芹"}, c.Authors)
	assert.Equal(t, []string{"清朝"}, c.Tags)
	assert.Equal(t, "zh", c.Language)
	assert.Equal(t, "https://zh.wikisource.org/wiki/%E7%B4%85%E6%A8%93%E5%A4%A2", c.SourceURL)

	got, err := p.Get(context.Background(), "7683")
	require.NoError(t, err)
	assert.Equal(t, "紅樓夢", got.Title)

	_, err = p.Get(context.Background(), "999999")
	assert.ErrorIs(t, err, scrape.ErrNotFound)

	_, err = p.Get(context.Background(), "999998")
	assert.ErrorIs(t, err, scrape.ErrNotFound)

	fallbackCand, err := p.Get(context.Background(), "8888")
	require.NoError(t, err)
	assert.Equal(t, "搜尋摘要降級", fallbackCand.Description)
}
