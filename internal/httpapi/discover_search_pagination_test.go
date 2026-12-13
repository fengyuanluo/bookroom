package httpapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/httpapi"
	"bookroom/internal/testutil"
)

type pageRecorder struct {
	mu    sync.Mutex
	pages map[string][]string
}

func (r *pageRecorder) add(path, page string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pages[path] = append(r.pages[path], page)
}

func (r *pageRecorder) get(path string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.pages[path]...)
}

// uploadPaginationBook adds one searchable work to the shared library so the instant local
// step has something to emit on page 1.
func uploadPaginationBook(t *testing.T, apiSrv *httptest.Server, token string) {
	t.Helper()
	p := testutil.WriteEPUB(t, t.TempDir(), "santi.epub", testutil.EPUB{
		Title: "三体", Author: "刘慈欣", Subjects: []string{"科幻"}, Salt: "1",
	})
	data, err := os.ReadFile(p)
	require.NoError(t, err)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "santi.epub")
	require.NoError(t, err)
	_, err = fw.Write(data)
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	req, err := http.NewRequest(http.MethodPost, apiSrv.URL+"/api/v1/books", &buf)
	require.NoError(t, err)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(body))
}

type searchStream struct {
	libraryItems []string
	done         map[string]any
	sawLibrary   bool
}

func runSearchStream(t *testing.T, apiSrv *httptest.Server, token, query string) searchStream {
	t.Helper()
	resp := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/search?"+query, http.MethodGet, token, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	defer resp.Body.Close()
	var out searchStream
	for _, ev := range readSSE(t, resp.Body) {
		switch ev.Event {
		case "results":
			var rp struct {
				SourceID string `json:"sourceId"`
				Items    []struct {
					Name string `json:"name"`
				} `json:"items"`
			}
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &rp))
			if rp.SourceID == "library" {
				out.sawLibrary = true
				for _, it := range rp.Items {
					out.libraryItems = append(out.libraryItems, it.Name)
				}
			}
		case "done":
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &out.done))
		}
	}
	require.NotNil(t, out.done, "stream must end with a done event")
	return out
}

// newPaginationUpstream serves two synthetic sources: /hits returns a hit on every page,
// /first returns a hit only on page 1, and both record the page each upstream request carried.
func newPaginationUpstream(t *testing.T) (*httptest.Server, *pageRecorder) {
	t.Helper()
	rec := &pageRecorder{pages: map[string][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		rec.add(r.URL.Path, page)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/first" && page != "1" {
			_, _ = fmt.Fprint(w, `{"items":[]}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"items":[{"name":"命中-%s-%s","author":"作者","bookUrl":"%s/book/%s-%s"}]}`,
			strings.TrimPrefix(r.URL.Path, "/"), page, r.URL.Path, page, strings.TrimPrefix(r.URL.Path, "/"))
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func newPaginationServer(t *testing.T, upstream *httptest.Server) (*httptest.Server, string) {
	t.Helper()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	apiSrv, repo, adminTok, _ := setupPerfAPIServer(t, []string{u.Host}, 0, 30*time.Second,
		func(d *httpapi.Deps) { d.DiscoverSearchConcurrency = 4 },
	)
	for _, id := range []string{"src_hits", "src_first"} {
		seedSearchSource(t, repo, upstream, id, "/"+strings.TrimPrefix(id, "src_"))
	}
	return apiSrv, adminTok
}

// Omitted page must stay exactly page 1: local library hits are emitted, upstream sources are
// called with page=1, and the done event carries page plus hasMore while keeping every old field.
func TestDiscoverSearchPaginationDefaultIsPage1WithLocalHits(t *testing.T) {
	upstream, rec := newPaginationUpstream(t)
	apiSrv, token := newPaginationServer(t, upstream)
	uploadPaginationBook(t, apiSrv, token)

	stream := runSearchStream(t, apiSrv, token, "q="+url.QueryEscape("三体"))
	require.True(t, stream.sawLibrary, "page 1 must emit instant local library hits")
	require.NotEmpty(t, stream.libraryItems)
	assert.Contains(t, stream.libraryItems, "三体")
	assert.Equal(t, []string{"1"}, rec.get("/hits"))
	assert.Equal(t, []string{"1"}, rec.get("/first"))

	assert.Equal(t, float64(2), stream.done["total"])
	assert.Equal(t, float64(2), stream.done["searched"])
	assert.Equal(t, float64(2), stream.done["availableTotal"])
	assert.Equal(t, false, stream.done["truncated"])
	assert.Equal(t, false, stream.done["capped"])
	assert.Equal(t, float64(1), stream.done["page"])
	assert.Equal(t, true, stream.done["hasMore"])
}

// page=2 must never replay local library hits (the local list has no paging) and must forward
// page=2 verbatim to every upstream source.
func TestDiscoverSearchPaginationPage2SkipsLocalHitsAndForwardsPage(t *testing.T) {
	upstream, rec := newPaginationUpstream(t)
	apiSrv, token := newPaginationServer(t, upstream)
	uploadPaginationBook(t, apiSrv, token)

	stream := runSearchStream(t, apiSrv, token, "q="+url.QueryEscape("三体")+"&page=2")
	assert.False(t, stream.sawLibrary, "page 2 must not emit local library hits")
	assert.Empty(t, stream.libraryItems)
	assert.Equal(t, []string{"2"}, rec.get("/hits"))
	assert.Equal(t, []string{"2"}, rec.get("/first"))
	assert.Equal(t, float64(2), stream.done["page"])
	assert.Equal(t, true, stream.done["hasMore"], "a source with page-2 hits must report hasMore")
}

// hasMore must be accurate per request: when only a source that is exhausted after page 1 is in
// scope, page 2 yields no hits and hasMore=false.
func TestDiscoverSearchPaginationHasMoreFalseWhenPageHasNoHits(t *testing.T) {
	upstream, rec := newPaginationUpstream(t)
	apiSrv, token := newPaginationServer(t, upstream)

	stream := runSearchStream(t, apiSrv, token, "q=x&page=2&scope=src_first")
	assert.Equal(t, []string{"2"}, rec.get("/first"))
	assert.Empty(t, rec.get("/hits"), "out-of-scope source must not be searched")
	assert.Equal(t, float64(2), stream.done["page"])
	assert.Equal(t, false, stream.done["hasMore"])
}
