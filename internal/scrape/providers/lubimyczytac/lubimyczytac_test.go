package lubimyczytac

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

const searchHTML = `<html><body>
<div class="book-card">
  <img class="book-card__cover-image" src="https://s.lubimyczytac.pl/upload/books/1/1319612-170x243.jpg" />
  <div class="book-card__info-box">
    <a class="book-card__title" href="/ksiazka/5216768/solaris"> Solaris </a>
    <div class="book-card__author"><a href="/autor/54/stanislaw-lem">Stanisław Lem</a></div>
  </div>
</div>
</body></html>`

const detailHTML = `<html><head>
<meta property="books:isbn" content="9788308049051" />
<meta property="books:author" content="Stanisław Lem" />
<meta property="og:image" content="https://s.lubimyczytac.pl/upload/books/1/1319612-352x500.jpg" />
</head><body>
<h1 class="book__title"> Solaris </h1>
<span class="book__txt"><a href="/wydawnictwo/123/wydawnictwo-literackie">Wydawnictwo Literackie</a></span>
<dl>
  <dt>Kategoria:</dt><dd><a href="/kategoria/sf">fantasy, science fiction</a></dd>
  <dt>Cykl:</dt><dd><a href="/cykl/1/solaris">Dzieła wybrane (tom 3)</a></dd>
  <dt>Data wydania:</dt><dd>2012-05-10</dd>
  <dt>Liczba stron:</dt><dd>340</dd>
  <dt>Język:</dt><dd>polski</dd>
  <dt>ISBN:</dt><dd>9788308049051</dd>
</dl>
<div id="book-description">Powieść science fiction o planecie pokrytej oceanem.</div>
</body></html>`

func TestLubimyczytacSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/szukaj/ksiazki":
			_, _ = fmt.Fprint(w, searchHTML)
		case "/ksiazka/5216768/solaris":
			_, _ = fmt.Fprint(w, detailHTML)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(true)
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "Solaris"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, "5216768/solaris", cands[0].ProviderID)
	assert.Equal(t, "Solaris", cands[0].Title)
	assert.Equal(t, []string{"Stanisław Lem"}, cands[0].Authors)

	got, err := p.Get(context.Background(), "5216768/solaris")
	require.NoError(t, err)
	assert.Equal(t, "Solaris", got.Title)
	assert.Equal(t, []string{"Stanisław Lem"}, got.Authors)
	assert.Equal(t, "Wydawnictwo Literackie", got.Publisher)
	assert.Equal(t, "2012-05-10", got.Published)
	assert.Equal(t, "9788308049051", got.ISBN)
	assert.Equal(t, "pl", got.Language)
	require.NotNil(t, got.PageCount)
	assert.Equal(t, 340, *got.PageCount)
	assert.Equal(t, "Dzieła wybrane", got.Series)
	require.NotNil(t, got.SeriesIndex)
	assert.Equal(t, 3.0, *got.SeriesIndex)
	assert.Equal(t, []string{"fantasy", "science fiction"}, got.Tags)
	assert.Equal(t, "Powieść science fiction o planecie pokrytej oceanem.", got.Description)

	for _, bad := range []string{"", ".", "..", "../../internal?x=1#bar", "5216768/../../evil", "5216768/solaris?x=1", "5216768/"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}

func TestLubimyczytacOptInAndAntiBot(t *testing.T) {
	ok, _ := New(false).Enabled()
	assert.False(t, ok)
	assert.Equal(t, scrape.RiskScraping, descriptor.RiskLevel)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, "<html><title>Just a moment...</title></html>")
	}))
	defer srv.Close()

	p := New(true)
	p.Base = srv.URL
	p.c.SetHTTPClient(srv.Client())
	_, err := p.Search(context.Background(), scrape.Query{Title: "Solaris"})
	var abe *scrape.AntiBotError
	require.True(t, errors.As(err, &abe))
}
