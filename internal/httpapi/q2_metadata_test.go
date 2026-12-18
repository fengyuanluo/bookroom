package httpapi_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/searchrank"
)

func TestQ2SearchOriginsHintMergeRejectionAndCacheBackfill(t *testing.T) {
	var searchCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			searchCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			// Two anonymous works with the same title across sources; plus rich book hit.
			_, _ = fmt.Fprintf(w, `{"books":[
				{"name":"云边小店","author":"张嘉佳","kind":"文学, 已完结, 2020","intro":"暖心小说","wordCount":"18万字","coverUrl":"http://%s/cov.png","bookUrl":"http://%s/book?id=101"},
				{"name":"匿名之书","author":"","kind":"随笔","bookUrl":"http://%s/book?id=202"}
			]}`, r.Host, r.Host, r.Host)
		case "/book":
			id := r.URL.Query().Get("id")
			w.Header().Set("Content-Type", "application/json")
			if id == "101" {
				// Partial BookInfo missing intro & coverUrl, recovered cleanly from 10m hit cache!
				_, _ = fmt.Fprintf(w, `{"name":"云边小店","author":"张嘉佳","kind":"文学, 2020","tocUrl":"http://%s/toc/101"}`, r.Host)
				return
			}
			_, _ = fmt.Fprintf(w, `{"name":"云边小店","author":"张嘉佳","kind":"文学","tocUrl":"http://%s/toc/101"}`, r.Host)
		case "/toc/101":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"chapters":[{"title":"第1章","url":"http://%s/ch/1"}]}`, r.Host)
		case "/ch/1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"content":"正文内容"}`)
		case "/cov.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	apiSrv, repo, userTok := setupImportEnv(t, upstream, 1)
	for _, id := range []string{"src_q2_a", "src_q2_b"} {
		_, err := repo.UpsertSource(t.Context(), legado.BookSource{
			SourceID:       id,
			BookSourceURL:  upstream.URL + "/base/" + id,
			BookSourceName: id,
			BookSourceType: legado.SourceTypeText,
			Enabled:        true,
			IsTrusted:      true,
			SearchURL:      upstream.URL + "/search?q={{key}}",
			RuleSearch: &legado.SearchRule{
				BookList:  "$.books[*]",
				Name:      "$.name",
				Author:    "$.author",
				Kind:      "$.kind",
				Intro:     "$.intro",
				WordCount: "$.wordCount",
				CoverURL:  "$.coverUrl",
				BookURL:   "$.bookUrl",
			},
			RuleBookInfo: &legado.BookInfoRule{Name: "$.name", Author: "$.author", Kind: "$.kind", Intro: "$.intro", CoverURL: "$.coverUrl", TocURL: "$.tocUrl"},
			RuleToc:      &legado.TocRule{ChapterList: "$.chapters[*]", ChapterName: "$.title", ChapterURL: "$.url"},
			RuleContent:  &legado.ContentRule{Content: "$.content"},
		}, true)
		require.NoError(t, err)
	}

	// 1. Anonymous/empty authors stay unmerged across sources, and OriginHit carries full fields.
	merged := searchrank.MergeAndRank("匿名之书", true, []searchrank.Candidate{
		{Name: "匿名之书", Author: "", SourceID: "src_a", SourceName: "A", BookURL: "http://a/1", Intro: "intro A", WordCount: "10万字"},
		{Name: "匿名之书", Author: "Unknown", SourceID: "src_b", SourceName: "B", BookURL: "http://b/2", Intro: "intro B", WordCount: "20万字"},
	})
	require.Len(t, merged, 2, "empty/placeholder author hits from distinct sources must not merge")
	require.Equal(t, "intro A", merged[0].Origins[0].Intro)
	require.Equal(t, "10万字", merged[0].Origins[0].WordCount)

	// 2. Warm 10-minute hit cache via SSE discover/search, then import with compatible + rejected fields in metadataHint.
	sReq, _ := http.NewRequest(http.MethodGet, apiSrv.URL+"/api/v1/discover/search?q=云边&scope=src_q2_a", nil)
	sReq.Header.Set("Authorization", "Bearer "+userTok)
	sResp, err := http.DefaultClient.Do(sReq)
	require.NoError(t, err)
	_, _ = io.ReadAll(sResp.Body)
	sResp.Body.Close()
	require.Equal(t, http.StatusOK, sResp.StatusCode)
	callsBeforeImport := searchCalls.Load()
	require.Equal(t, int32(1), callsBeforeImport)

	// Import id=101: backfillBookInfo hits cache (0 extra search RPC!), hint fills publisher + published,
	// BookInfo wins title/author, and invalid javascript: hint coverUrl would be ignored/or skipped.
	respImp := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/import", http.MethodPost, userTok, map[string]any{
		"sourceId": "src_q2_a",
		"bookUrl":  upstream.URL + "/book?id=101&utm_source=test",
		"metadataHint": map[string]any{
			"name":      "云边小店",
			"author":    "张嘉佳",
			"publisher": "湖南文艺出版社",
			"language":  "zh-CN",
		},
	})
	rawImp, _ := io.ReadAll(respImp.Body)
	respImp.Body.Close()
	require.Equal(t, http.StatusCreated, respImp.StatusCode, string(rawImp))
	require.Equal(t, callsBeforeImport, searchCalls.Load(), "10m hit cache should satisfy partial BookInfo backfill without extra search RPC")

	var out struct {
		WorkID          string `json:"workId"`
		MetadataApplied struct {
			Source   string   `json:"source"`
			Fields   []string `json:"fields"`
			Cover    bool     `json:"cover"`
			Rejected []string `json:"rejected"`
		} `json:"metadataApplied"`
		Book struct {
			Title       string   `json:"title"`
			Authors     []string `json:"authors"`
			Description string   `json:"description"`
			Publisher   string   `json:"publisher"`
			Tags        []string `json:"tags"`
		} `json:"book"`
	}
	require.NoError(t, json.Unmarshal(rawImp, &out))
	require.Equal(t, "云边小店", out.Book.Title)
	require.Equal(t, []string{"张嘉佳"}, out.Book.Authors)
	require.Equal(t, "暖心小说", out.Book.Description)
	require.Equal(t, "湖南文艺出版社", out.Book.Publisher)
	require.Equal(t, []string{"文学"}, out.Book.Tags)
	require.True(t, out.MetadataApplied.Cover)
	require.Equal(t, "bookInfo", out.MetadataApplied.Source)

	// 3. Mismatched hint identity gets rejected and recorded in metadataApplied.rejected!
	respMismatch := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/import", http.MethodPost, userTok, map[string]any{
		"sourceId": "src_q2_b",
		"bookUrl":  upstream.URL + "/book?id=101",
		"metadataHint": map[string]any{
			"name":      "完全不相关的假书名",
			"publisher": "假出版社",
		},
	})
	rawMM, _ := io.ReadAll(respMismatch.Body)
	respMismatch.Body.Close()
	require.Equal(t, http.StatusCreated, respMismatch.StatusCode, string(rawMM))
	var outMM map[string]any
	require.NoError(t, json.Unmarshal(rawMM, &outMM))
	ma, _ := outMM["metadataApplied"].(map[string]any)
	require.Contains(t, ma["rejected"], "hint:name-mismatch")

	// 4. SSE error includes integer status field.
	eventsErr := importDiscoverSSE(t, apiSrv, userTok, "src_q2_a", upstream.URL+"/missing-book")
	var errStatus float64
	for _, ev := range eventsErr {
		if ev.Event == "error" {
			var p map[string]any
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &p))
			errStatus, _ = p["status"].(float64)
		}
	}
	require.NotZero(t, errStatus)
	_ = strings.TrimSpace("")
}
