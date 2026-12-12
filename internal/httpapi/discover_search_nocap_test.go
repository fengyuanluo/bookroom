package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/httpapi"
	"bookroom/internal/legado"
)

type sseEvent struct {
	Event string
	Data  string
}

func readSSE(t *testing.T, body io.Reader) []sseEvent {
	t.Helper()
	var out []sseEvent
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	cur := sseEvent{}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			cur.Event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.Data = strings.TrimPrefix(line, "data: ")
			out = append(out, cur)
			cur = sseEvent{}
		}
	}
	require.NoError(t, sc.Err())
	return out
}

func seedSearchSource(t *testing.T, repo *legado.Repo, upstream *httptest.Server, id, path string) {
	t.Helper()
	_, err := repo.UpsertSource(context.Background(), legado.BookSource{
		SourceID:       id,
		BookSourceURL:  upstream.URL + "/base/" + id,
		BookSourceName: id,
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		IsTrusted:      true,
		SearchURL:      path + "?q={{key}}&page={{page}}",
		RuleSearch: &legado.SearchRule{
			BookList: "$.items[*]", Name: "$.name", Author: "$.author", BookURL: "$.bookUrl",
		},
	}, true)
	require.NoError(t, err)
}

// Every enabled source in scope must be searched, with accurate total/availableTotal progress.
func TestDiscoverSearchNoCapSearchesEveryEnabledSource(t *testing.T) {
	const nSources = 40
	var mu sync.Mutex
	hit := make(map[string]int, nSources)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := strings.TrimPrefix(r.URL.Path, "/s")
		if strings.HasPrefix(r.URL.Path, "/s") {
			mu.Lock()
			hit[idx]++
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"items":[{"name":"三体-%s","author":"刘慈欣","bookUrl":"%s/book"}]}`, idx, r.URL.Path)
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	apiSrv, repo, _, userTok := setupPerfAPIServer(t, []string{u.Host}, 0, 5*time.Minute,
		func(d *httpapi.Deps) {},
	)
	for i := range nSources {
		seedSearchSource(t, repo, upstream, fmt.Sprintf("src_nocap_%02d", i), fmt.Sprintf("/s%02d", i))
	}

	resp := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/search?q="+url.QueryEscape("三体"), http.MethodGet, userTok, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	defer resp.Body.Close()
	events := readSSE(t, resp.Body)

	var initial, done map[string]any
	var errs []string
	resultSources := map[string]struct{}{}
	for _, ev := range events {
		switch ev.Event {
		case "source_error":
			errs = append(errs, ev.Data)
		case "results":
			var rp struct {
				SourceID string `json:"sourceId"`
			}
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &rp))
			if rp.SourceID != "library" {
				resultSources[rp.SourceID] = struct{}{}
			}
		case "progress":
			var p map[string]any
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &p))
			if p["searched"] == float64(0) {
				initial = p
			}
		case "done":
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &done))
		}
	}
	require.NotNil(t, initial)
	require.Equal(t, float64(nSources), initial["total"])
	require.Equal(t, float64(nSources), initial["availableTotal"])
	require.Equal(t, false, initial["capped"])
	require.Empty(t, errs, "no source may fail")
	require.Len(t, resultSources, nSources, "every enabled source must return results")
	require.NotNil(t, done)
	require.Equal(t, float64(nSources), done["total"])
	require.Equal(t, float64(nSources), done["availableTotal"])
	require.Equal(t, float64(nSources), done["searched"])
	require.Equal(t, false, done["truncated"])

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, hit, nSources, "every enabled source must be contacted exactly once: %v", hit)
	for k, v := range hit {
		require.Equal(t, 1, v, "source %s searched %d times", k, v)
	}
}

// A per-source deadline must surface a classified timeout problem, not a literal source_error.
func TestDiscoverSearchPerSourceTimeoutIsClassified(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/slow") {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"items":[{"name":"书%s","author":"a","bookUrl":"%s/book"}]}`, r.URL.Path, r.URL.Path)
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	apiSrv, repo, _, userTok := setupPerfAPIServer(t, []string{u.Host}, 0, 10*time.Second,
		func(d *httpapi.Deps) {
			d.DiscoverSearchPerSourceTimeout = 150 * time.Millisecond
			d.DiscoverSearchConcurrency = 8
		},
	)
	for i := range 4 {
		seedSearchSource(t, repo, upstream, fmt.Sprintf("src_fast_%d", i), fmt.Sprintf("/s%d", i))
	}
	seedSearchSource(t, repo, upstream, "src_slow", "/slow")

	resp := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/search?q=x", http.MethodGet, userTok, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	defer resp.Body.Close()
	events := readSSE(t, resp.Body)

	var sawTimeout bool
	var done map[string]any
	for _, ev := range events {
		switch ev.Event {
		case "source_error":
			var p struct {
				SourceID string `json:"sourceId"`
				Code     string `json:"code"`
				Detail   string `json:"detail"`
			}
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &p))
			if p.SourceID == "src_slow" {
				require.Equal(t, "timeout", p.Code)
				require.NotEmpty(t, p.Detail)
				sawTimeout = true
			}
		case "done":
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &done))
		}
	}
	require.True(t, sawTimeout, "slow source must emit code=timeout")
	require.Equal(t, float64(5), done["total"])
	require.Equal(t, float64(5), done["searched"])
}

// Client disconnect must stop the search instead of blocking until the whole-search deadline.
func TestDiscoverSearchClientCancelStopsWorkers(t *testing.T) {
	var cancellations atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
			cancellations.Add(1)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"items":[]}`)
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	apiSrv, repo, _, userTok := setupPerfAPIServer(t, []string{u.Host}, 0, time.Minute)
	for i := range 6 {
		seedSearchSource(t, repo, upstream, fmt.Sprintf("src_cancel_%d", i), fmt.Sprintf("/s%d", i))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiSrv.URL+"/api/v1/discover/search?q=x", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+userTok)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	// Read the initial progress frame (proves the stream started and workers were fed), then cancel.
	br := bufio.NewReader(resp.Body)
	_, err = br.ReadString('\n')
	require.NoError(t, err)
	cancel()

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = io.Copy(io.Discard, br)
	}()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("search stream did not stop within 2s of client cancellation")
	}
}
