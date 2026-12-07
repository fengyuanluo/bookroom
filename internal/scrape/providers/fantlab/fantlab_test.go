package fantlab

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

func TestFantLabSearchAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search-works":
			_, _ = fmt.Fprint(w, `{
				"matches": [{
					"work_id": 3104,
					"rusname": "Солярис",
					"name": "Solaris",
					"all_autor_rusname": "Станислав Лем",
					"year": 1961,
					"keywords": "Планеты разумные; Орбитальная станция",
					"pic_edition_id_auto": 121417
				}]
			}`)
		case "/work/3104/extended":
			_, _ = fmt.Fprint(w, `{
				"work_id": 3104,
				"work_name": "Солярис",
				"work_year": 1961,
				"lang_code": "pl",
				"image": "/images/editions/big/121417?r=1643254880",
				"work_description": "Роман [work=3104]Солярис[/work].",
				"authors": [{"name": "Станислав Лем", "role": "autor"}],
				"classificatory": {
					"genre_group": [{
						"genre": [{"label": "Фантастика", "genre": [{"label": "Научная фантастика"}]}]
					}]
				},
				"editions_blocks": {
					"10": {
						"list": [{
							"isbn": "978-5-17-123456-0",
							"publisher": "[pub=1]АСТ[/pub]",
							"series": "[series=2]Классика[/series]",
							"pages": 288
						}]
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
	p.WebBase = "https://fantlab.ru"
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "Solaris"})
	require.NoError(t, err)
	require.Len(t, cands, 1)

	c := cands[0]
	assert.Equal(t, "fantlab", c.Provider)
	assert.Equal(t, "3104", c.ProviderID)
	assert.Equal(t, "Солярис", c.Title)
	assert.Equal(t, []string{"Станислав Лем"}, c.Authors)
	assert.Equal(t, "1961", c.Published)
	assert.Equal(t, []string{"Планеты разумные", "Орбитальная станция"}, c.Tags)
	assert.Equal(t, "https://fantlab.ru/images/editions/big/121417", c.CoverURL)

	got, err := p.Get(context.Background(), "3104")
	require.NoError(t, err)
	assert.Equal(t, "https://fantlab.ru/images/editions/big/121417?r=1643254880", got.CoverURL)
	assert.Equal(t, "Роман Солярис.", got.Description)
	assert.Equal(t, "АСТ", got.Publisher)
	assert.Equal(t, "Классика", got.Series)
	require.NotNil(t, got.PageCount)
	assert.Equal(t, 288, *got.PageCount)
	assert.Equal(t, "9785171234560", got.ISBN)
	assert.Equal(t, []string{"Фантастика", "Научная фантастика"}, got.Tags)

	for _, bad := range []string{"", ".", "..", "../3104", "+3104"} {
		_, err = p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}

func TestFantLabDisabledByDefault(t *testing.T) {
	ok, _ := New(false).Enabled()
	assert.False(t, ok)
}
