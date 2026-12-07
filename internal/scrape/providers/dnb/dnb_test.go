package dnb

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

const marcXMLFixture = `<?xml version="1.0" encoding="UTF-8"?>
<searchRetrieveResponse xmlns="http://www.loc.gov/zing/srw/">
  <version>1.1</version>
  <numberOfRecords>1</numberOfRecords>
  <records>
    <record>
      <recordSchema>MARC21-xml</recordSchema>
      <recordPacking>xml</recordPacking>
      <recordData>
        <record xmlns="http://www.loc.gov/MARC21/slim" type="Bibliographic">
          <controlfield tag="001">1395282102</controlfield>
          <datafield tag="020" ind1=" " ind2=" ">
            <subfield code="a">9783328115373</subfield>
          </datafield>
          <datafield tag="041" ind1=" " ind2=" ">
            <subfield code="a">ger</subfield>
          </datafield>
          <datafield tag="100" ind1="1" ind2=" ">
            <subfield code="a">Kafka, Franz</subfield>
          </datafield>
          <datafield tag="245" ind1="1" ind2="0">
            <subfield code="a">&#152;Der&#156; Prozess</subfield>
            <subfield code="b">Roman</subfield>
          </datafield>
          <datafield tag="264" ind1=" " ind2="1">
            <subfield code="b">Penguin</subfield>
            <subfield code="c">2024</subfield>
          </datafield>
          <datafield tag="300" ind1=" " ind2=" ">
            <subfield code="a">256 Seiten</subfield>
          </datafield>
          <datafield tag="490" ind1="1" ind2=" ">
            <subfield code="a">Penguin Klassiker</subfield>
            <subfield code="v">12</subfield>
          </datafield>
          <datafield tag="650" ind1=" " ind2="7">
            <subfield code="a">Weltliteratur</subfield>
          </datafield>
          <datafield tag="655" ind1=" " ind2="7">
            <subfield code="a">Roman</subfield>
          </datafield>
        </record>
      </recordData>
    </record>
  </records>
</searchRetrieveResponse>`

func TestDNBSearchAndGet(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query().Get("query"))
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprint(w, marcXMLFixture)
	}))
	defer srv.Close()

	p := New(true)
	p.Base = srv.URL
	p.CoverBase = srv.URL
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(50)

	cands, err := p.Search(context.Background(), scrape.Query{Title: "Der Prozess", Author: "Franz Kafka"})
	require.NoError(t, err)
	require.Len(t, cands, 1)
	assert.Equal(t, `tit="Der Prozess" and per="Franz Kafka"`, queries[0])

	c := cands[0]
	assert.Equal(t, "dnb", c.Provider)
	assert.Equal(t, "1395282102", c.ProviderID)
	assert.Equal(t, "Der Prozess: Roman", c.Title)
	assert.Equal(t, []string{"Kafka, Franz"}, c.Authors)
	assert.Equal(t, "Penguin", c.Publisher)
	assert.Equal(t, "2024", c.Published)
	assert.Equal(t, "de", c.Language)
	assert.Equal(t, "9783328115373", c.ISBN)
	require.NotNil(t, c.PageCount)
	assert.Equal(t, 256, *c.PageCount)
	assert.Equal(t, "Penguin Klassiker", c.Series)
	require.NotNil(t, c.SeriesIndex)
	assert.Equal(t, 12.0, *c.SeriesIndex)
	assert.Equal(t, []string{"Weltliteratur", "Roman"}, c.Tags)
	assert.Equal(t, srv.URL+"/opac/mvb/cover?isbn=9783328115373", c.CoverURL)

	got, err := p.Get(context.Background(), "1395282102")
	require.NoError(t, err)
	assert.Equal(t, "idn=1395282102", queries[1])
	assert.Equal(t, "Der Prozess: Roman", got.Title)
}

func TestDNBDisabledByDefault(t *testing.T) {
	ok, _ := New(false).Enabled()
	assert.False(t, ok)

	assert.Equal(t, `foo\\`, escapeSRU(`foo\`))
	assert.Equal(t, `foo\\\"bar`, escapeSRU(`foo\"bar`))

	p := New(true)
	for _, bad := range []string{"", ".", "..", "a/b"} {
		_, err := p.Get(context.Background(), bad)
		assert.ErrorIs(t, err, scrape.ErrNotFound)
	}
}
