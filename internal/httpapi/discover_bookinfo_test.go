package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

// zlibSourceJSON is the production BOOK2API · Z-Library BookSource shape (raw_json from
// legado_sources, credential header replaced with a test token). JSONPath rules are verbatim.
const zlibSourceJSON = `{
  "sourceId": %q,
  "bookSourceUrl": %q,
  "bookSourceName": "BOOK2API · Z-Library",
  "bookSourceGroup": "BOOK2API",
  "bookSourceType": 3,
  "customOrder": 6,
  "enabled": true,
  "enabledExplore": true,
  "enabledCookieJar": false,
  "concurrentRate": "2/1000",
  "header": "{\"Accept\":\"application/json\",\"Authorization\":\"Bearer test-consumer-token\"}",
  "bookSourceComment": "Direct-HTTP Z-Library mirror failover file channel (type=3) with explore feeds and daily quota tracking.",
  "lastUpdateTime": 0,
  "respondTime": 180000,
  "weight": 0,
  "exploreUrl": "[]",
  "ruleExplore": {},
  "searchUrl": %q,
  "ruleSearch": {
    "bookList": "$.items[*]",
    "name": "$.name",
    "author": "$.author",
    "kind": "$.kind",
    "intro": "$.intro",
    "coverUrl": "$.coverUrl",
    "wordCount": "$.wordCount",
    "lastChapter": "$.lastChapter",
    "bookUrl": "$.bookUrl"
  },
  "ruleBookInfo": {
    "name": "$.name",
    "author": "$.author",
    "intro": "$.intro",
    "kind": "$.kind",
    "lastChapter": "$.lastChapter",
    "coverUrl": "$.coverUrl",
    "wordCount": "$.wordCount",
    "downloadUrls": "$.downloadUrls[*]"
  },
  "isTrusted": true,
  "subId": ""
}`

func seedZlibSource(t *testing.T, repo *legado.Repo, srv *httptest.Server) string {
	t.Helper()
	const id = "src_zlib_bookinfo_test"
	raw := fmt.Sprintf(zlibSourceJSON, id, srv.URL+"/c/zlib", srv.URL+"/c/zlib/search?key={{key}}&page={{page}}")
	var src legado.BookSource
	require.NoError(t, json.Unmarshal([]byte(raw), &src))
	require.NotNil(t, src.RuleBookInfo)
	require.Equal(t, "$.name", src.RuleBookInfo.Name)
	src.IsTrusted = true
	_, err := repo.UpsertSource(context.Background(), src, true)
	require.NoError(t, err)
	return id
}

func discoverBookURL(t *testing.T, apiSrv *httptest.Server, token, sourceID, bookURL string) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet,
		apiSrv.URL+"/api/v1/discover/book?source="+url.QueryEscape(sourceID)+"&url="+url.QueryEscape(bookURL), nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	return resp, body
}

// A complete book2api /c/zlib/book JSON payload must yield the metadata directly: the JSONPath
// rules are applied to the response body, never to the request URL or the wrapper payload.
func TestDiscoverBookInfoZlibFullJSONPayload(t *testing.T) {
	const innerURL = "https://1lib.sk/book/pZqbjpKoOK/%E6%96%97%E7%BD%97%E5%A4%A7%E9%99%86.html"
	var searchCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/c/zlib/search":
			searchCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case "/c/zlib/book":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"author":"唐家三少","coverUrl":"https://covers.example/cover.jpg","downloadUrls":["http://%s/c/zlib/file?ref=test"],"id":%q,"intro":"封面显示标题缺失，请补充标题代码","kind":"Chinese,2020","name":"斗罗大陆"}`, r.Host, innerURL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	apiSrv, repo, userTok := setupImportEnv(t, upstream, 0)
	sourceID := seedZlibSource(t, repo, upstream)
	bookURL := upstream.URL + "/c/zlib/book?id=" + url.QueryEscape(innerURL)

	resp, body := discoverBookURL(t, apiSrv, userTok, sourceID, bookURL)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Equal(t, "斗罗大陆", body["name"])
	require.Equal(t, "Chinese,2020", body["kind"])
	require.Equal(t, "封面显示标题缺失，请补充标题代码", body["intro"])
	require.Equal(t, float64(legado.SourceTypeFile), body["sourceType"])
	require.Equal(t, int32(0), searchCalls.Load(), "complete payload must not trigger a recovery search")
}

// book2api returns a 200 partial payload with an empty name whenever its mirror scrape fails.
// The detail endpoint must recover metadata from the source's search feed by exact book-URL match.
func TestDiscoverBookInfoZlibBackfillsPartialPayload(t *testing.T) {
	const innerURL = "https://z-library.sk/book/ZODoAMXlvL/%E6%96%97%E7%BD%97%E5%A4%A7%E9%99%86.html"
	var searchQueries []string
	var searchMu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/c/zlib/search":
			searchMu.Lock()
			searchQueries = append(searchQueries, r.URL.Query().Get("key"))
			searchMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"hasNext":true,"items":[`+
				`{"author":"唐家三少","bookUrl":"http://%[1]s/c/zlib/book?id=%[2]s","coverUrl":"https://covers.example/cover.jpg","kind":"EPUB,3.97 MB,Chinese,2018","name":"斗罗大陆","wordCount":"3.97 MB"},`+
				`{"author":"other","bookUrl":"http://%[1]s/c/zlib/book?id=https%%3A%%2F%%2Fz-library.sk%%2Fbook%%2Fother.html","name":"other"}]}`,
				r.Host, url.QueryEscape(innerURL))
		case "/c/zlib/book":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"downloadUrls":["http://%s/c/zlib/file?ref=test"],"id":%q,"name":""}`, r.Host, innerURL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	apiSrv, repo, userTok := setupImportEnv(t, upstream, 0)
	sourceID := seedZlibSource(t, repo, upstream)
	bookURL := upstream.URL + "/c/zlib/book?id=" + url.QueryEscape(innerURL)

	resp, body := discoverBookURL(t, apiSrv, userTok, sourceID, bookURL)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Equal(t, "斗罗大陆", body["name"], "empty upstream name must be recovered from search")
	require.Equal(t, "唐家三少", body["author"])
	require.Equal(t, "EPUB,3.97 MB,Chinese,2018", body["kind"])
	require.Equal(t, "https://covers.example/cover.jpg", body["coverUrl"])
	require.Equal(t, "3.97 MB", body["wordCount"])
	searchMu.Lock()
	gotQueries := append([]string(nil), searchQueries...)
	searchMu.Unlock()
	require.Len(t, gotQueries, 1)
	require.Equal(t, "斗罗大陆", gotQueries[0], "search key must come from the URL title slug")
}

// Upstream failures must surface as clean RFC 9457 problems with stable codes, never raw
// "unexpected status: N" transport text.
func TestDiscoverBookInfoMapsUpstreamFailures(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/book/404":
			w.WriteHeader(http.StatusNotFound)
		case "/book/401":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"auth_required","detail":"login required"}`))
		case "/book/503":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	apiSrv, repo, userTok := setupImportEnv(t, upstream, 0)
	sourceID := seedZlibSource(t, repo, upstream)

	cases := []struct {
		path       string
		wantStatus int
		wantType   string
	}{
		{"/book/404", http.StatusNotFound, "/problems/not_found"},
		{"/book/401", http.StatusUnauthorized, "/problems/auth_required"},
		{"/book/503", http.StatusBadGateway, "/problems/upstream_error"},
	}
	for _, tc := range cases {
		t.Run(strings.TrimPrefix(tc.path, "/book/"), func(t *testing.T) {
			resp, body := discoverBookURL(t, apiSrv, userTok, sourceID, upstream.URL+tc.path)
			require.Equal(t, tc.wantStatus, resp.StatusCode, body)
			require.Equal(t, tc.wantType, body["type"])
			detail, _ := body["detail"].(string)
			require.NotEmpty(t, detail)
			require.NotContains(t, strings.ToLower(detail), "unexpected status")
			require.NotContains(t, strings.ToLower(detail), "net/http")
		})
	}
}
