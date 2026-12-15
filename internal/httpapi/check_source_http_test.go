package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

type checkSSEResult struct {
	SourceID      string   `json:"sourceId"`
	Ok            bool     `json:"ok"`
	InvalidGroups []string `json:"invalidGroups"`
	Group         string   `json:"group"`
}

func runLegadoCheckSSE(t *testing.T, apiURL, token string, body map[string]any) (map[string]checkSSEResult, map[string]any) {
	t.Helper()
	resp := doBearerJSON(t, apiURL+"/api/v1/legado/sources/check", http.MethodPost, token, body)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	results := map[string]checkSSEResult{}
	var done map[string]any
	sc := bufio.NewScanner(resp.Body)
	cur := ""
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ") {
			cur = strings.TrimPrefix(line, "event: ")
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		switch cur {
		case "result":
			var r checkSSEResult
			require.NoError(t, json.Unmarshal([]byte(payload), &r))
			results[r.SourceID] = r
		case "done":
			require.NoError(t, json.Unmarshal([]byte(payload), &done))
		}
	}
	require.NoError(t, sc.Err())
	return results, done
}

func TestCheckLegadoSourcesSSEModesAndCategoryContentDecoupling(t *testing.T) {
	var (
		searchCalls  atomic.Int32
		bookCalls    atomic.Int32
		tocCalls     atomic.Int32
		chapterCalls atomic.Int32
		exploreCalls atomic.Int32
	)
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search":
			searchCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"items":[{"name":"检查测试书","author":"作者","bookUrl":"%s/book/1"}]}`, upstream.URL)
		case "/explore/1":
			exploreCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"items":[{"name":"发现测试书","author":"作者","bookUrl":"%s/book/1"}]}`, upstream.URL)
		case "/book/1":
			bookCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"name":"检查测试书","author":"作者","tocUrl":"%s/toc/1"}`, upstream.URL)
		case "/toc/1":
			tocCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"chapters":[{"title":"第一章","url":"%s/chapter/1"}]}`, upstream.URL)
		case "/chapter/1":
			chapterCalls.Add(1)
			_, _ = w.Write([]byte(`{"content":"第一章正文"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	apiSrv, repo, adminTok, _ := setupPerfAPIServer(t, []string{u.Host}, 0, time.Minute)
	ctx := context.Background()
	src, err := repo.UpsertSource(ctx, legado.BookSource{
		SourceID:       "src_check_modes",
		BookSourceURL:  upstream.URL,
		BookSourceName: "CheckModes",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		IsTrusted:      true,
		SearchURL:      upstream.URL + "/search?q={{key}}",
		ExploreURL:     "热门::" + upstream.URL + "/explore/1",
		RuleSearch:     &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", BookURL: "$.bookUrl"},
		RuleExplore:    &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", BookURL: "$.bookUrl"},
		RuleBookInfo:   &legado.BookInfoRule{Name: "$.name", Author: "$.author", TocURL: "$.tocUrl"},
		RuleToc:        &legado.TocRule{ChapterList: "$.chapters[*]", ChapterName: "$.title", ChapterURL: "$.url"},
		RuleContent:    &legado.ContentRule{Content: "$.content"},
	}, true)
	require.NoError(t, err)
	reset := func() {
		searchCalls.Store(0)
		bookCalls.Store(0)
		tocCalls.Store(0)
		chapterCalls.Store(0)
		exploreCalls.Store(0)
	}

	t.Run("quick skips discovery and content", func(t *testing.T) {
		reset()
		results, done := runLegadoCheckSSE(t, apiSrv.URL, adminTok, map[string]any{
			"ids": []string{src.SourceID}, "mode": "quick", "timeoutSeconds": 30,
		})
		require.True(t, results[src.SourceID].Ok, "%+v", results[src.SourceID])
		require.EqualValues(t, 1, done["total"])
		require.EqualValues(t, 1, done["passed"])
		require.GreaterOrEqual(t, searchCalls.Load(), int32(1))
		require.GreaterOrEqual(t, bookCalls.Load(), int32(1))
		require.GreaterOrEqual(t, tocCalls.Load(), int32(1))
		require.Zero(t, chapterCalls.Load(), "quick mode must skip content")
		require.Zero(t, exploreCalls.Load(), "quick mode must skip discovery")
	})

	t.Run("search_only runs search only", func(t *testing.T) {
		reset()
		results, _ := runLegadoCheckSSE(t, apiSrv.URL, adminTok, map[string]any{
			"ids": []string{src.SourceID}, "mode": "search_only", "timeoutSeconds": 30,
		})
		require.True(t, results[src.SourceID].Ok, "%+v", results[src.SourceID])
		require.GreaterOrEqual(t, searchCalls.Load(), int32(1))
		require.Zero(t, bookCalls.Load())
		require.Zero(t, tocCalls.Load())
		require.Zero(t, chapterCalls.Load())
		require.Zero(t, exploreCalls.Load())
	})

	t.Run("checkCategory false with checkContent true still fetches toc and chapter", func(t *testing.T) {
		reset()
		results, _ := runLegadoCheckSSE(t, apiSrv.URL, adminTok, map[string]any{
			"ids": []string{src.SourceID}, "timeoutSeconds": 30,
			"checkDomain": false, "checkSearch": true, "checkDiscovery": false,
			"checkInfo": true, "checkCategory": false, "checkContent": true,
		})
		require.True(t, results[src.SourceID].Ok, "%+v", results[src.SourceID])
		require.GreaterOrEqual(t, searchCalls.Load(), int32(1))
		require.GreaterOrEqual(t, tocCalls.Load(), int32(1))
		require.GreaterOrEqual(t, chapterCalls.Load(), int32(1))
	})
}

func TestCheckLegadoSourcesSSEQuickHostCircuitBreaker(t *testing.T) {
	var missingCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		missingCalls.Add(1)
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	apiSrv, repo, adminTok, _ := setupPerfAPIServer(t, []string{u.Host}, 0, time.Minute)
	ctx := context.Background()
	var ids []string
	for i := 0; i < 4; i++ {
		src, uerr := repo.UpsertSource(ctx, legado.BookSource{
			SourceID:       fmt.Sprintf("src_breaker_%d", i),
			BookSourceURL:  fmt.Sprintf("%s#breaker-%d", upstream.URL, i),
			BookSourceName: fmt.Sprintf("Breaker %d", i),
			BookSourceType: legado.SourceTypeText,
			Enabled:        true,
			IsTrusted:      true,
			SearchURL:      upstream.URL + "/missing?q={{key}}",
			RuleSearch:     &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", BookURL: "$.bookUrl"},
		}, true)
		require.NoError(t, uerr)
		ids = append(ids, src.SourceID)
	}
	results, done := runLegadoCheckSSE(t, apiSrv.URL, adminTok, map[string]any{
		"ids": ids, "mode": "quick", "timeoutSeconds": 30, "concurrency": 1,
	})
	require.Len(t, results, 4)
	for _, id := range ids {
		require.False(t, results[id].Ok)
		require.Contains(t, results[id].InvalidGroups, "网站失效")
	}
	require.EqualValues(t, 4, done["failed"])
	require.EqualValues(t, 3, missingCalls.Load(), "fourth source on tripped host must skip network calls")
}
