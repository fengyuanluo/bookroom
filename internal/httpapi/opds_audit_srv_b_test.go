package httpapi_test

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/library"
	"bookroom/internal/testutil"
)

type auditOPDSFeed struct {
	Links []struct {
		Rel  string `xml:"rel,attr"`
		Href string `xml:"href,attr"`
	} `xml:"link"`
	Entries []struct {
		ID string `xml:"id"`
	} `xml:"entry"`
}

func (f auditOPDSFeed) href(rel string) string {
	for _, l := range f.Links {
		if l.Rel == rel {
			return l.Href
		}
	}
	return ""
}

func fetchOPDSFeed(t *testing.T, e *env, reqPath string) (*http.Response, auditOPDSFeed) {
	t.Helper()
	req, err := http.NewRequest("GET", e.srv.URL+reqPath, nil)
	require.NoError(t, err)
	req.SetBasicAuth("admin", "adminpass")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	var parsed auditOPDSFeed
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, xml.Unmarshal(body, &parsed))
	}
	return resp, parsed
}

// Regression S4-02 & S4-06: 3-page /opds/books pagination never leaks stale or duplicate cursor params,
// and forged offset cursors above maxOPDSOffsetFallback return 400.
func TestAudit_S4_02_S4_06_OpdsBooksPaginationAndForgedCursor(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	for i := range 60 {
		ep := testutil.WriteEPUB(t, e.dataDir, fmt.Sprintf("opds-b%02d.epub", i), testutil.EPUB{
			Title: fmt.Sprintf("OPDS Book %02d", i), Author: "Author",
		})
		_, _, err := e.deps.Lib.IngestFile(ctx, ep, library.IngestOptions{})
		require.NoError(t, err)
	}

	resp1, p1 := fetchOPDSFeed(t, e, "/opds/books?sort=added")
	require.Equal(t, http.StatusOK, resp1.StatusCode)
	require.Len(t, p1.Entries, 25)
	uNext1, err := url.Parse(p1.href("next"))
	require.NoError(t, err)
	require.NotEmpty(t, uNext1.Query().Get("cursor"))

	resp2, p2 := fetchOPDSFeed(t, e, uNext1.RequestURI())
	require.Equal(t, http.StatusOK, resp2.StatusCode)
	require.Len(t, p2.Entries, 25)

	uFirst, err := url.Parse(p2.href("first"))
	require.NoError(t, err)
	uPrev, err := url.Parse(p2.href("previous"))
	require.NoError(t, err)
	uSelf, err := url.Parse(p2.href("self"))
	require.NoError(t, err)
	uNext2, err := url.Parse(p2.href("next"))
	require.NoError(t, err)

	assert.Empty(t, uFirst.Query().Get("cursor"))
	assert.Empty(t, uPrev.Query().Get("cursor"))
	assert.Len(t, uSelf.Query()["cursor"], 1)
	assert.Len(t, uNext2.Query()["cursor"], 1)

	resp3, p3 := fetchOPDSFeed(t, e, uNext2.RequestURI())
	require.Equal(t, http.StatusOK, resp3.StatusCode)
	assert.Len(t, p3.Entries, 10)
	assert.NotEqual(t, p2.Entries[0].ID, p3.Entries[0].ID)

	forged := library.EncodeCursor(100_000_000)
	respBad, _ := fetchOPDSFeed(t, e, "/opds/books?cursor="+url.QueryEscape(forged))
	assert.Equal(t, http.StatusBadRequest, respBad.StatusCode)
}
