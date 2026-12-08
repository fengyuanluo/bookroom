package comicvine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/scrape"
)

func TestComicVineEnabled(t *testing.T) {
	p := New("")
	ok, reason := p.Enabled()
	assert.False(t, ok)
	assert.Equal(t, "set BOOKROOM_COMICVINE_KEY", reason)

	p2 := New("secret-cv-key")
	ok, reason = p2.Enabled()
	assert.True(t, ok)
	assert.Empty(t, reason)
}

func TestComicVineSearchGetAndErrorCodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NotEmpty(t, r.Header.Get("User-Agent"))
		key := r.URL.Query().Get("api_key")
		switch key {
		case "bad-key":
			fmt.Fprint(w, `{"status_code":100,"error":"Invalid API Key","results":[]}`)
			return
		case "rate-limited":
			fmt.Fprint(w, `{"status_code":107,"error":"Rate limit exceeded","results":[]}`)
			return
		}
		switch r.URL.Path {
		case "/search/":
			assert.Equal(t, "volume,issue", r.URL.Query().Get("resources"))
			assert.Equal(t, "Batman", r.URL.Query().Get("query"))
			fmt.Fprint(w, `{"status_code":1,"error":"OK","results":[{"id":796,"resource_type":"volume","name":"Batman","start_year":"1940","deck":"The Dark Knight","publisher":{"name":"DC Comics"},"image":{"original_url":"https://comicvine.gamespot.com/batman.jpg"},"site_detail_url":"https://comicvine.gamespot.com/batman/4050-796/"}]}`)
		case "/volume/4050-796/":
			fmt.Fprint(w, `{"status_code":1,"error":"OK","results":{"id":796,"name":"Batman","start_year":"1940","description":"<p>Caped Crusader</p>","person_credits":[{"name":"Bill Finger","role":"writer"},{"name":"Bob Kane","role":"artist"}],"publisher":{"name":"DC Comics"},"image":{"super_url":"https://comicvine.gamespot.com/super.jpg"}}}`)
		default:
			fmt.Fprint(w, `{"status_code":101,"error":"Object Not Found","results":[]}`)
		}
	}))
	defer srv.Close()

	p := New("test-key")
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "Batman"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, "796", cands[0].ProviderID)
	assert.Equal(t, "DC Comics", cands[0].Publisher)
	assert.Equal(t, "1940", cands[0].Published)
	assert.Equal(t, model.WorkTypeComic, cands[0].WorkType)

	got, err := p.Get(context.Background(), "796")
	require.NoError(t, err)
	assert.Equal(t, []string{"Bill Finger", "Bob Kane"}, got.Authors)
	assert.Equal(t, "Caped Crusader", got.Description)
	assert.Equal(t, "https://comicvine.gamespot.com/super.jpg", got.CoverURL)

	pBad := New("bad-key")
	pBad.Base = srv.URL
	pBad.c.SetHTTPClient(srv.Client())
	_, err = pBad.Search(context.Background(), scrape.Query{Title: "Batman"})
	var ae *scrape.AuthError
	require.ErrorAs(t, err, &ae)

	pRate := New("rate-limited")
	pRate.Base = srv.URL
	pRate.c.SetHTTPClient(srv.Client())
	_, err = pRate.Search(context.Background(), scrape.Query{Title: "Batman"})
	var pe *scrape.PauseError
	require.True(t, errors.As(err, &pe))

	for _, bad := range []string{"", ".", "..", "4000-../1", "796?x=1"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}

	err = p.checkStatus(cvEnvelope{StatusCode: 100, Error: "leaked test-key"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "test-key")
}
