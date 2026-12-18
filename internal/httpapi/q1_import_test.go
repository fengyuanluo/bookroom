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
)

func TestQ1DiscoverImportMirrorsDedupDraftResumeAndTotalSlots(t *testing.T) {
	var bookCalls, tocCalls, chCalls atomic.Int32
	var failCh2 atomic.Bool
	failCh2.Store(true)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/book/serial":
			bookCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"name":"续抓奇书","author":"作者","intro":"简介","tocUrl":"http://%s/toc/serial"}`, r.Host)
		case "/toc/serial":
			tocCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			// Include a volume header (no URL) + 3 real chapters -> slots == 3, total must be 3!
			_, _ = fmt.Fprintf(w, `{"chapters":[
				{"title":"第一卷","isVolume":true,"url":""},
				{"title":"第1章","url":"http://%s/ch/0"},
				{"title":"第2章","url":"http://%s/ch/1"},
				{"title":"第3章","url":"http://%s/ch/2"}
			]}`, r.Host, r.Host, r.Host)
		case "/ch/0", "/ch/1":
			chCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"content":"chapter body %s"}`, r.URL.Path)
		case "/ch/2":
			chCalls.Add(1)
			if failCh2.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"content":"chapter body /ch/2"}`)

		case "/book/filemirror":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"name":"多镜像文件","author":"作者","downloadUrls":["http://%s/dl/bad","http://%s/dl/good"]}`, r.Host, r.Host)
		case "/dl/bad":
			w.WriteHeader(http.StatusBadGateway)
		case "/dl/good":
			w.Header().Set("Content-Disposition", `attachment; filename="mirror.txt"`)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = fmt.Fprint(w, strings.Repeat("mirror fallback content line.\n", 10))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	apiSrv, repo, userTok := setupImportEnv(t, upstream, 1)
	_, err := repo.UpsertSource(t.Context(), legado.BookSource{
		SourceID:       "src_resume",
		BookSourceURL:  upstream.URL + "/base/src_resume",
		BookSourceName: "src_resume",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		IsTrusted:      true,
		RuleBookInfo:   &legado.BookInfoRule{Name: "$.name", Author: "$.author", Intro: "$.intro", TocURL: "$.tocUrl"},
		RuleToc:        &legado.TocRule{ChapterList: "$.chapters[*]", ChapterName: "$.title", ChapterURL: "$.url", IsVolume: "$.isVolume"},
		RuleContent:    &legado.ContentRule{Content: "$.content"},
	}, true)
	require.NoError(t, err)
	seedFileSource(t, repo, upstream, "src_mirror", "/book/filemirror")

	// 1. First serial import fails permanently at ch/2 after saving ch/0 and ch/1 drafts.
	eventsFail := importDiscoverSSE(t, apiSrv, userTok, "src_resume", upstream.URL+"/book/serial")
	hasError := false
	for _, ev := range eventsFail {
		if ev.Event == "error" {
			hasError = true
		}
	}
	require.True(t, hasError)
	chCallsAfterFail := chCalls.Load()
	require.GreaterOrEqual(t, chCallsAfterFail, int32(2))

	// 2. Fix /ch/2 and re-import: drafts for ch/0 and ch/1 are resumed (chCalls increases by only 1!).
	failCh2.Store(false)
	chCalls.Store(0)
	eventsOK := importDiscoverSSE(t, apiSrv, userTok, "src_resume", upstream.URL+"/book/serial")
	var gotTotal int
	var doneWorkID string
	for _, ev := range eventsOK {
		switch ev.Event {
		case "progress":
			var p struct {
				Stage   string `json:"stage"`
				Current int    `json:"current"`
				Total   int    `json:"total"`
			}
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &p))
			if p.Stage == "chapters" {
				gotTotal = p.Total
			}
		case "done":
			var d map[string]any
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &d))
			doneWorkID, _ = d["workId"].(string)
		}
	}
	require.Equal(t, 3, gotTotal, "chapter SSE total must equal real chapter slot count excluding volume headers")
	require.NotEmpty(t, doneWorkID)
	require.Equal(t, int32(1), chCalls.Load(), "only the failed chapter /ch/2 should be re-fetched on resume")

	// 3. Re-importing same source_id + book_url deduplicates without fetching any chapter bodies!
	chCalls.Store(0)
	respDedup := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/import", http.MethodPost, userTok, map[string]any{
		"sourceId": "src_resume",
		"bookUrl":  upstream.URL + "/book/serial",
	})
	rawDedup, _ := io.ReadAll(respDedup.Body)
	respDedup.Body.Close()
	require.Equal(t, http.StatusCreated, respDedup.StatusCode, string(rawDedup))
	require.Zero(t, chCalls.Load(), "pre-import dedup must not fetch chapters again when chapter count matches")

	// 4. File source mirror fallback skips /dl/bad and succeeds via /dl/good.
	respMirror := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/import", http.MethodPost, userTok, map[string]any{
		"sourceId": "src_mirror",
		"bookUrl":  upstream.URL + "/book/filemirror",
	})
	rawMirror, _ := io.ReadAll(respMirror.Body)
	respMirror.Body.Close()
	require.Equal(t, http.StatusCreated, respMirror.StatusCode, string(rawMirror))
	var mirrorOut map[string]any
	require.NoError(t, json.Unmarshal(rawMirror, &mirrorOut))
	require.Equal(t, "TXT", mirrorOut["format"])

	_ = legado.SourceTypeFile
}
