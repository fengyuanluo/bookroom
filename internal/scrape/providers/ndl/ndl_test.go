package ndl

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

const sampleSRU = `<?xml version="1.0" encoding="UTF-8"?>
<searchRetrieveResponse xmlns="http://www.loc.gov/zing/srw/">
  <version>1.2</version>
  <numberOfRecords>1</numberOfRecords>
  <records>
    <record>
      <recordSchema>info:srw/schema/1/dc-v1.1</recordSchema>
      <recordPacking>string</recordPacking>
      <recordData>&lt;rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:dcterms="http://purl.org/dc/terms/" xmlns:dcndl="http://ndl.go.jp/dcndl/terms/" xmlns:foaf="http://xmlns.com/foaf/0.1/"&gt;
        &lt;dcndl:BibResource rdf:about="https://ndlsearch.ndl.go.jp/books/R100000002-I026042867#material"&gt;
          &lt;dcterms:identifier rdf:datatype="http://ndl.go.jp/dcndl/terms/NDLBibID"&gt;026042867&lt;/dcterms:identifier&gt;
          &lt;dcterms:identifier rdf:datatype="http://ndl.go.jp/dcndl/terms/ISBN"&gt;978-4-04-869274-8&lt;/dcterms:identifier&gt;
          &lt;dc:title&gt;&lt;rdf:Description&gt;&lt;rdf:value&gt;サンプル書籍&lt;/rdf:value&gt;&lt;/rdf:Description&gt;&lt;/dc:title&gt;
          &lt;dc:creator&gt;山田太郎 著&lt;/dc:creator&gt;
          &lt;dcterms:publisher&gt;&lt;foaf:Agent&gt;&lt;foaf:name&gt;KADOKAWA&lt;/foaf:name&gt;&lt;/foaf:Agent&gt;&lt;/dcterms:publisher&gt;
          &lt;dcterms:issued&gt;2015.1&lt;/dcterms:issued&gt;
          &lt;dc:subject&gt;&lt;rdf:Description&gt;&lt;rdf:value&gt;日本文学&lt;/rdf:value&gt;&lt;/rdf:Description&gt;&lt;/dc:subject&gt;
          &lt;dc:language&gt;jpn&lt;/dc:language&gt;
        &lt;/dcndl:BibResource&gt;
      &lt;/rdf:RDF&gt;</recordData>
    </record>
  </records>
</searchRetrieveResponse>`

func TestNDLSearchAndGet(t *testing.T) {
	var lastQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/sru", r.URL.Path)
		assert.Equal(t, "searchRetrieve", r.URL.Query().Get("operation"))
		assert.Equal(t, "1.2", r.URL.Query().Get("version"))
		assert.Equal(t, "dcndl", r.URL.Query().Get("recordSchema"))
		lastQuery = r.URL.Query().Get("query")
		if lastQuery == `isbn="9780000000002"` {
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><error><code>429</code><message>Too Many Requests</message></error>`)
			return
		}
		fmt.Fprint(w, sampleSRU)
	}))
	defer srv.Close()

	p := New(true, srv.URL)
	p.c.SetHTTPClient(srv.Client())
	p.c.SetRateLimit(100) // speed up unit test
	ctx := context.Background()

	ok, _ := New(false, "").Enabled()
	assert.False(t, ok)
	assert.False(t, descriptor.DefaultEnabled)

	cands, err := p.Search(ctx, scrape.Query{Title: "サンプル書籍", Author: "山田太郎"})
	require.NoError(t, err)
	assert.Equal(t, `title="サンプル書籍" AND creator="山田太郎"`, lastQuery)
	require.Len(t, cands, 1)
	c := cands[0]
	assert.Equal(t, "026042867", c.ProviderID)
	assert.Equal(t, "サンプル書籍", c.Title)
	assert.Equal(t, []string{"山田太郎"}, c.Authors)
	assert.Equal(t, "KADOKAWA", c.Publisher)
	assert.Equal(t, "2015-01", c.Published)
	assert.Equal(t, "9784048692748", c.ISBN)
	assert.Equal(t, []string{"日本文学"}, c.Tags)
	assert.Equal(t, "ja", c.Language)
	assert.Equal(t, "https://ndlsearch.ndl.go.jp/books/R100000002-I026042867", c.SourceURL)

	got, err := p.Get(ctx, "9784048692748")
	require.NoError(t, err)
	assert.Equal(t, `isbn="9784048692748"`, lastQuery)
	assert.Equal(t, "026042867", got.ProviderID)

	_, err = p.Get(ctx, "9780000000002")
	var pe *scrape.PauseError
	require.ErrorAs(t, err, &pe)
	assert.Equal(t, 429, pe.StatusCode)
}

func TestNDLNoBaseURLSetting(t *testing.T) {
	for _, f := range descriptor.SettingsSchema {
		assert.NotEqual(t, "baseUrl", f.Key)
	}
	rp, ok := scrape.LookupRegistered("ndl")
	require.True(t, ok)
	p, err := rp.Factory(scrape.RuntimeConfig{
		Settings: map[string]string{"baseUrl": "http://127.0.0.1:9999"},
	})
	require.NoError(t, err)
	assert.Equal(t, defaultBase, p.(*Provider).Base)
	assert.Equal(t, "foo bar", cleanCQL(`foo\"bar`))
}
