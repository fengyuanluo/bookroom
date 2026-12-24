package httpapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/httpapi"
	"bookroom/internal/legado"
	"bookroom/internal/store"
)

func TestR2_S9_01_DiscoverImportRepairsUnhealthySerialWithoutDuplicate(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/book/r2":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"name":"修复测试书","author":"作者","intro":"简介","tocUrl":"http://%s/toc/r2"}`, r.Host)
		case "/toc/r2":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"chapters":[
				{"title":"第1章","url":"http://%s/ch/0"},
				{"title":"第2章","url":"http://%s/ch/1"}
			]}`, r.Host, r.Host)
		case "/ch/0", "/ch/1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"content":"repaired chapter body %s"}`, r.URL.Path)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	var st *store.Store
	apiSrv, repo, userTok, _ := setupPerfAPIServer(t, []string{u.Host}, 0, time.Minute, func(d *httpapi.Deps) {
		st = d.Store
		d.ImportFetcher = httpapi.NewImportFetcher(httpapi.ImportFetchOptions{AllowLoopback: true})
		d.DiscoverImportConcurrency = 1
		d.DiscoverImportRetryBackoff = func(int) time.Duration { return 0 }
	})
	require.NotNil(t, st)

	_, err = repo.UpsertSource(t.Context(), legado.BookSource{
		SourceID:       "src_r2_repair",
		BookSourceURL:  upstream.URL + "/base/src_r2_repair",
		BookSourceName: "src_r2_repair",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		IsTrusted:      true,
		RuleBookInfo:   &legado.BookInfoRule{Name: "$.name", Author: "$.author", Intro: "$.intro", TocURL: "$.tocUrl"},
		RuleToc:        &legado.TocRule{ChapterList: "$.chapters[*]", ChapterName: "$.title", ChapterURL: "$.url"},
		RuleContent:    &legado.ContentRule{Content: "$.content"},
	}, true)
	require.NoError(t, err)

	// 1. Initial import succeeds.
	events1 := importDiscoverSSE(t, apiSrv, userTok, "src_r2_repair", upstream.URL+"/book/r2")
	var workID1 string
	for _, ev := range events1 {
		if ev.Event == "done" {
			var d map[string]any
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &d))
			workID1, _ = d["workId"].(string)
		}
	}
	require.NotEmpty(t, workID1)

	// 2. Corrupt the stored clean_xhtml to simulate an empty chapter cache row.
	_, err = st.W.ExecContext(t.Context(), `UPDATE serial_chapters SET clean_xhtml = '' WHERE work_id = ? AND chapter_idx = 0`, workID1)
	require.NoError(t, err)

	// 3. Re-import must detect unhealthy chapters, repair in place, and keep the SAME workId.
	events2 := importDiscoverSSE(t, apiSrv, userTok, "src_r2_repair", upstream.URL+"/book/r2")
	var workID2 string
	for _, ev := range events2 {
		if ev.Event == "done" {
			var d map[string]any
			require.NoError(t, json.Unmarshal([]byte(ev.Data), &d))
			workID2, _ = d["workId"].(string)
		}
	}
	require.Equal(t, workID1, workID2, "repairing an unhealthy serial must rebuild existing workId, not duplicate")

	var workCount int
	require.NoError(t, st.R.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM works`).Scan(&workCount))
	require.Equal(t, 1, workCount)

	var emptyCount int
	require.NoError(t, st.R.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM serial_chapters WHERE work_id = ? AND LENGTH(clean_xhtml) = 0`, workID1).Scan(&emptyCount))
	require.Zero(t, emptyCount)
}
