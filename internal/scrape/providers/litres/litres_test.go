package litres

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

func TestLitResSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/foundation/api/search":
			_, _ = fmt.Fprint(w, `{
				"status": 200,
				"payload": {
					"data": [{
						"type": "text_book",
						"instance": {
							"id": 64637966,
							"title": "Солярис",
							"cover_url": "/pub/c/cover/64637966.jpg",
							"url": "/book/stanislav-lem/solyaris-64637966/",
							"language_code": "ru",
							"date_written_at": "2021-03-27",
							"persons": [
								{"full_name": "Станислав Лем", "role": "author"},
								{"full_name": "Иван Иванов", "role": "translator"}
							],
							"series": [{"name": "Шедевры фантастики", "art_order": 2}]
						}
					}]
				}
			}`)
		case "/foundation/api/arts/64637966":
			_, _ = fmt.Fprint(w, `{
				"status": 200,
				"payload": {
					"data": {
						"id": 64637966,
						"title": "Солярис",
						"cover_url": "/pub/c/cover/64637966.jpg",
						"url": "/book/stanislav-lem/solyaris-64637966/",
						"language_code": "ru",
						"isbn": "978-5-17-123456-0",
						"publisher": {"name": "АСТ"},
						"publication_date": "2021-04-01T00:00:00",
						"html_annotation": "<p>Классический &laquo;Солярис&raquo;.</p>",
						"persons": [{"full_name": "Станислав Лем", "role": "author"}],
						"genres": [{"name": "Научная фантастика"}],
						"tags": [{"name": "Классика"}, {"name": "Научная фантастика"}]
					}
				}
			}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := New(true)
	p.Base = srv.URL
	p.WebBase = "https://www.litres.ru"
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "Солярис"})
	require.NoError(t, err)
	require.Len(t, cands, 1)

	c := cands[0]
	assert.Equal(t, "litres", c.Provider)
	assert.Equal(t, "64637966", c.ProviderID)
	assert.Equal(t, "Солярис", c.Title)
	assert.Equal(t, []string{"Станислав Лем"}, c.Authors)
	assert.Equal(t, "https://www.litres.ru/pub/c/cover/64637966.jpg", c.CoverURL)
	assert.Equal(t, "https://www.litres.ru/book/stanislav-lem/solyaris-64637966/", c.SourceURL)
	assert.Equal(t, "Шедевры фантастики", c.Series)
	require.NotNil(t, c.SeriesIndex)
	assert.Equal(t, 2.0, *c.SeriesIndex)

	got, err := p.Get(context.Background(), "64637966")
	require.NoError(t, err)
	assert.Equal(t, "9785171234560", got.ISBN)
	assert.Equal(t, "АСТ", got.Publisher)
	assert.Equal(t, "2021-04-01", got.Published)
	assert.Equal(t, "Классический «Солярис».", got.Description)
	assert.Equal(t, []string{"Научная фантастика", "Классика"}, got.Tags)
}

func TestLitResDisabledByDefault(t *testing.T) {
	assert.False(t, descriptor.Capabilities.ISBN)
	ok, _ := New(false).Enabled()
	assert.False(t, ok)

	p := New(true)
	for _, bad := range []string{"", ".", "..", "../1", "+1"} {
		_, err := p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
