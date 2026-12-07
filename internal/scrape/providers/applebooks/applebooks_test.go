package applebooks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/scrape"
)

func TestAppleBooksRegistryAndDescriptor(t *testing.T) {
	rp, ok := scrape.LookupRegistered("applebooks")
	require.True(t, ok)
	assert.Equal(t, 30, rp.Descriptor.DefaultPriority)
	assert.True(t, rp.Descriptor.DefaultEnabled)
	assert.Equal(t, scrape.RiskOfficial, rp.Descriptor.RiskLevel)

	p, err := rp.Factory(scrape.RuntimeConfig{
		Settings: map[string]string{"country": "jp"},
	})
	require.NoError(t, err)
	ab, ok := p.(*Provider)
	require.True(t, ok)
	assert.Equal(t, "jp", ab.Country)
	enabled, reason := ab.Enabled()
	assert.True(t, enabled)
	assert.Empty(t, reason)

	for _, bad := range []string{"us@evil.com", "usa", "12", "../"} {
		_, err := rp.Factory(scrape.RuntimeConfig{
			Settings: map[string]string{"country": bad},
		})
		assert.Error(t, err, "factory must reject invalid country code %q", bad)
	}
	assert.Equal(t, "us", New(true, "invalid-country").Country)
}

func TestAppleBooksSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			assert.Equal(t, "ebook", r.URL.Query().Get("media"))
			assert.Equal(t, "cn", r.URL.Query().Get("country"))
			fmt.Fprint(w, `{
				"resultCount": 1,
				"results": [{
					"trackId": 920389098,
					"trackName": "The Three-Body Problem",
					"artistName": "Cixin Liu & Ken Liu",
					"description": "<b>Winner</b><br /><br />A mind-bending &amp; epic tale.",
					"genres": ["Science Fiction", "Books", "Science Fiction", "Sci-Fi & Fantasy"],
					"releaseDate": "2014-11-11T08:00:00Z",
					"artworkUrl100": "https://is1-ssl.mzstatic.com/image/thumb/Publication/v4/100x100bb.jpg",
					"trackViewUrl": "https://books.apple.com/us/book/id920389098",
					"averageUserRating": 4.7
				}]
			}`)
		case "/lookup":
			if r.URL.Query().Get("id") == "999999" {
				fmt.Fprint(w, `{"resultCount": 0, "results": []}`)
				return
			}
			assert.Equal(t, "920389098", r.URL.Query().Get("id"))
			fmt.Fprint(w, `{
				"resultCount": 1,
				"results": [{
					"trackId": 920389098,
					"trackName": "The Three-Body Problem",
					"artistName": "Cixin Liu",
					"description": "<p>First novel in the trilogy.</p>",
					"genres": ["Science Fiction"],
					"releaseDate": "2014-11-11T08:00:00Z",
					"artworkUrl100": "https://is1-ssl.mzstatic.com/image/thumb/Publication/v4/100x100bb.jpg",
					"trackViewUrl": "https://books.apple.com/us/book/id920389098"
				}]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(true, "cn")
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "Three-Body", Author: "Liu"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "applebooks", c.Provider)
	assert.Equal(t, "920389098", c.ProviderID)
	assert.Equal(t, "The Three-Body Problem", c.Title)
	assert.Equal(t, []string{"Cixin Liu", "Ken Liu"}, c.Authors)
	assert.Equal(t, "Winner\n\nA mind-bending & epic tale.", c.Description)
	assert.Equal(t, []string{"Science Fiction", "Sci-Fi & Fantasy"}, c.Tags)
	assert.Equal(t, "2014-11-11", c.Published)
	assert.Equal(t, "https://is1-ssl.mzstatic.com/image/thumb/Publication/v4/600x600bb.jpg", c.CoverURL)
	assert.Equal(t, "https://books.apple.com/us/book/id920389098", c.SourceURL)

	got, err := p.Get(context.Background(), "920389098")
	require.NoError(t, err)
	assert.Equal(t, "First novel in the trilogy.", got.Description)

	_, err = p.Get(context.Background(), "999999")
	assert.ErrorIs(t, err, scrape.ErrNotFound)

	// Search by ISBN must not forge c.ISBN when iTunes response carries no ISBN.
	byISBN, err := p.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	require.NoError(t, err)
	require.Len(t, byISBN, 1)
	assert.Empty(t, byISBN[0].ISBN)
}

func TestAppleBooksRateLimitError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	p := New(true, "us")
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	_, err := p.Search(context.Background(), scrape.Query{ISBN: "9780765382030"})
	var pe *scrape.PauseError
	require.True(t, errors.As(err, &pe))
	assert.Equal(t, "applebooks", pe.Provider)
}
