package httpapi_test

import (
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

func TestCheckSerialWorkUpdateConcurrentSkipsVolumes(t *testing.T) {
	var (
		expanded     atomic.Bool
		inFlight     atomic.Int32
		maxInFlight  atomic.Int32
		chapterCalls atomic.Int32
	)
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/book/1":
			_, _ = fmt.Fprintf(w, `{"name":"连载测试","author":"作者","tocUrl":"%s/toc"}`, upstream.URL)
		case r.URL.Path == "/toc":
			chs := []map[string]any{
				{"title": "第一章", "url": upstream.URL + "/chapter/1"},
				{"title": "第二章", "url": upstream.URL + "/chapter/2"},
			}
			if expanded.Load() {
				chs = append(chs,
					map[string]any{"title": "第三卷", "url": "", "isVolume": true},
					map[string]any{"title": "第三章", "url": upstream.URL + "/chapter/3"},
					map[string]any{"title": "第四卷", "url": "", "isVolume": true},
					map[string]any{"title": "第四章", "url": upstream.URL + "/chapter/4"},
				)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"chapters": chs})
		case strings.HasPrefix(r.URL.Path, "/chapter/"):
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			chapterCalls.Add(1)
			time.Sleep(120 * time.Millisecond)
			inFlight.Add(-1)
			_, _ = fmt.Fprintf(w, `{"content":"正文 %s"}`, r.URL.Path)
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
		SourceID:       "src_serial_update",
		BookSourceURL:  upstream.URL,
		BookSourceName: "SerialUpdate",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		IsTrusted:      true,
		RuleBookInfo:   &legado.BookInfoRule{Name: "$.name", Author: "$.author", TocURL: "$.tocUrl"},
		RuleToc: &legado.TocRule{
			ChapterList: "$.chapters[*]", ChapterName: "$.title", ChapterURL: "$.url", IsVolume: "$.isVolume",
		},
		RuleContent: &legado.ContentRule{Content: "$.content"},
	}, true)
	require.NoError(t, err)

	impResp := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/import", http.MethodPost, adminTok, map[string]any{
		"sourceId": src.SourceID,
		"bookUrl":  upstream.URL + "/book/1",
		"format":   "epub",
		"shelf":    "测试",
	})
	require.Equal(t, http.StatusCreated, impResp.StatusCode)
	var imported struct {
		WorkID       string `json:"workId"`
		ChapterCount int    `json:"chapterCount"`
	}
	require.NoError(t, json.NewDecoder(impResp.Body).Decode(&imported))
	_ = impResp.Body.Close()
	require.Equal(t, 2, imported.ChapterCount)

	expanded.Store(true)
	maxInFlight.Store(0)
	chapterCalls.Store(0)

	updResp := doBearerJSON(t, apiSrv.URL+"/api/v1/works/"+imported.WorkID+"/check-update", http.MethodPost, adminTok, nil)
	require.Equal(t, http.StatusOK, updResp.StatusCode)
	var updated struct {
		Updated      bool `json:"updated"`
		AddedCount   int  `json:"addedCount"`
		ChapterCount int  `json:"chapterCount"`
	}
	require.NoError(t, json.NewDecoder(updResp.Body).Decode(&updated))
	_ = updResp.Body.Close()
	require.True(t, updated.Updated)
	require.Equal(t, 2, updated.AddedCount, "volume headers with empty URL must be skipped")
	require.Equal(t, 4, updated.ChapterCount)
	require.EqualValues(t, 2, chapterCalls.Load())
	require.GreaterOrEqual(t, maxInFlight.Load(), int32(2), "new chapters must be fetched concurrently")
}
