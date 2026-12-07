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
}

func TestWikisourceSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, defaultUserAgent, r.Header.Get("User-Agent"))
		q := r.URL.Query()
		assert.Equal(t, "query", q.Get("action"))
		if q.Get("list") == "search" {
			fmt.Fprint(w, `{
				"query": {
					"search": [{"pageid": 7683, "title": "紅樓夢", "snippet": "<span>清代</span>長篇小說"}]
				}
			}`)
			return
		}
		if q.Get("pageids") == "999999" {
			fmt.Fprint(w, `{"query": {"pages": {"999999": {"pageid": 0, "missing": true}}}}`)
			return
		}
		_, _ = w.Write([]byte(`{
			"query": {
				"pages": {
					"7683": {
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
				}
			}
		}`))
	}))
	defer srv.Close()

	p := New(true, "zh")
	p.Endpoint = srv.URL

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
}
