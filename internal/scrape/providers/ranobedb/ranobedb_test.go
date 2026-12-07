package ranobedb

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

func TestRanobeDBSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v0/books":
			assert.Equal(t, "Spice and Wolf", r.URL.Query().Get("q"))
			fmt.Fprint(w, `{"books":[{"id":2787,"c_image_id":99999,"lang":"en","title":"Spice and Wolf, Vol. 1","c_release_date":20060225,"image":{"filename":"6sJgsm5lCjHXBMy0.jpg"}}]}`)
		case "/api/v0/book/2787":
			fmt.Fprint(w, `{"book":{"id":2787,"c_image_id":99999,"lang":"en","title":"Spice and Wolf, Vol. 1","description":"Traveling merchant Kraft Lawrence.","c_release_date":20060225,"image":{"filename":"6sJgsm5lCjHXBMy0.jpg"},"editions":[{"staff":[{"role_type":"author","name":"支倉凍砂"},{"role_type":"artist","name":"文倉十"}]}],"releases":[{"lang":"ja","isbn13":"9784840233026","pages":329,"release_date_parsed":"2006-02-25"},{"lang":"en","isbn13":"9780759531048","pages":240,"release_date_parsed":"2009-12-15"}],"publishers":[{"name":"KADOKAWA","publisher_type":"publisher","lang":"ja"},{"name":"Yen Press","publisher_type":"publisher","lang":"en"}],"series":{"title":"Spice and Wolf","books":[{"id":2787},{"id":2983}],"tags":[{"name":"fantasy"},{"name":"romance"}]}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(true, srv.URL)
	p.c.SetHTTPClient(srv.Client())
	ctx := context.Background()

	cands, err := p.Search(ctx, scrape.Query{Title: "Spice and Wolf"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	// Cover URL must use image.filename, never c_image_id.
	assert.Equal(t, "https://images.ranobedb.org/6sJgsm5lCjHXBMy0.jpg", cands[0].CoverURL)
	assert.Equal(t, "2006-02-25", cands[0].Published)
	require.NotNil(t, cands[0].SeriesIndex)
	assert.Equal(t, 1.0, *cands[0].SeriesIndex)

	full, err := p.Get(ctx, "2787")
	require.NoError(t, err)
	assert.Equal(t, "Spice and Wolf", full.Series)
	require.NotNil(t, full.SeriesIndex)
	assert.Equal(t, 1.0, *full.SeriesIndex)
	assert.Equal(t, "9780759531048", full.ISBN)
	assert.Equal(t, "Yen Press", full.Publisher)
	assert.Equal(t, []string{"支倉凍砂"}, full.Authors)
	assert.Equal(t, []string{"fantasy", "romance"}, full.Tags)
	require.NotNil(t, full.PageCount)
	assert.Equal(t, 240, *full.PageCount)

	_, err = p.Get(ctx, "not-an-id")
	assert.ErrorIs(t, err, scrape.ErrNotFound)

	for _, bad := range []string{"", ".", "..", "../2787", "+2787"} {
		_, err = p.Get(ctx, bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}

func TestRanobeDBHardening(t *testing.T) {
	assert.False(t, descriptor.Capabilities.ISBN)
	for _, f := range descriptor.SettingsSchema {
		assert.NotEqual(t, "baseUrl", f.Key)
	}
	rp, ok := scrape.LookupRegistered("ranobedb")
	require.True(t, ok)
	p, err := rp.Factory(scrape.RuntimeConfig{
		Settings: map[string]string{"baseUrl": "http://127.0.0.1:9999"},
	})
	require.NoError(t, err)
	assert.Equal(t, defaultBase, p.(*Provider).Base)
}
