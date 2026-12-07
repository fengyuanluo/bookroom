package openbd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

func TestOpenBDTitleOnlyFastReturnAndISBNLookup(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		assert.Equal(t, "/v1/get", r.URL.Path)
		switch r.URL.Query().Get("isbn") {
		case "9784780802047":
			fmt.Fprint(w, `[{"summary":{"isbn":"9784780802047","title":"おにぎりレシピ101","volume":"1","series":"料理シリーズ","publisher":"ポット出版","pubdate":"20140408","cover":"https://cover.openbd.jp/9784780802047.jpg","author":"山田玲子／著"},"onix":{"DescriptiveDetail":{"Contributor":[{"PersonName":{"content":"山田　玲子"}},{"PersonName":{"content":"水野　菜生"}}],"Extent":[{"ExtentType":"11","ExtentValue":"126"}]},"CollateralDetail":{"TextContent":[{"TextType":"02","Text":"Short"},{"TextType":"03","Text":"<p>Long description</p>"}]}}}]`)
		case "9780000000000":
			fmt.Fprint(w, `[null]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(true, srv.URL)
	p.c.SetHTTPClient(srv.Client())
	ctx := context.Background()

	// Title-only query must return empty slice with zero network calls.
	cands, err := p.Search(ctx, scrape.Query{Title: "おにぎりレシピ101"})
	require.NoError(t, err)
	assert.Empty(t, cands)
	assert.Equal(t, int32(0), hits.Load())

	// ISBN lookup
	cands, err = p.Search(ctx, scrape.Query{ISBN: "978-4-7808-0204-7"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "おにぎりレシピ101", c.Title)
	assert.Equal(t, "料理シリーズ", c.Series)
	require.NotNil(t, c.SeriesIndex)
	assert.Equal(t, 1.0, *c.SeriesIndex)
	assert.Equal(t, []string{"山田 玲子", "水野 菜生"}, c.Authors)
	assert.Equal(t, "ポット出版", c.Publisher)
	assert.Equal(t, "2014-04-08", c.Published)
	assert.Equal(t, "Long description", c.Description)
	assert.Equal(t, "https://cover.openbd.jp/9784780802047.jpg", c.CoverURL)
	assert.Equal(t, "ja", c.Language)
	require.NotNil(t, c.PageCount)
	assert.Equal(t, 126, *c.PageCount)

	// Null array response -> ErrNotFound on Get, empty on Search
	_, err = p.Get(ctx, "9780000000000")
	assert.ErrorIs(t, err, scrape.ErrNotFound)
}

func TestOpenBDNoBaseURLSetting(t *testing.T) {
	for _, f := range descriptor.SettingsSchema {
		assert.NotEqual(t, "baseUrl", f.Key)
	}
	rp, ok := scrape.LookupRegistered("openbd")
	require.True(t, ok)
	p, err := rp.Factory(scrape.RuntimeConfig{
		Settings: map[string]string{"baseUrl": "http://127.0.0.1:9999"},
	})
	require.NoError(t, err)
	assert.Equal(t, defaultBase, p.(*Provider).Base)
}
