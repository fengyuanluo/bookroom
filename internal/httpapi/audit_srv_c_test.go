package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
)

func TestAuditSrvC_EmptyChapterRescrapeAudioAuthAndLoginAction(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var blockRescrape atomic.Bool
	var emptyChHits atomic.Int32

	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/book/empty":
			fmt.Fprintf(w, `{"name":"空章测试","author":"作者","tocUrl":"%s/toc/empty"}`, upstream.URL)
		case "/toc/empty":
			fmt.Fprintf(w, `{"chapters":[{"title":"第1章","url":"%s/ch/ok"},{"title":"第2章","url":"%s/ch/blank"}]}`, upstream.URL, upstream.URL)
		case "/ch/ok":
			_, _ = w.Write([]byte(`{"content":"正常正文"}`))
		case "/ch/blank":
			emptyChHits.Add(1)
			_, _ = w.Write([]byte(`{"notice":"soft rate limit"}`))
		case "/book/race":
			fmt.Fprintf(w, `{"name":"竞态测试","author":"作者","tocUrl":"%s/toc/race"}`, upstream.URL)
		case "/toc/race":
			if blockRescrape.Load() {
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
			}
			fmt.Fprintf(w, `{"chapters":[{"title":"第1章","url":"%s/ch/ok"}]}`, upstream.URL)
		case "/audio/book":
			fmt.Fprintf(w, `{"name":"私密有声书","author":"主播","tocUrl":"%s/audio/toc"}`, upstream.URL)
		case "/audio/toc":
			fmt.Fprintf(w, `{"chapters":[{"title":"第1集","url":"%s/audio/ep1"}]}`, upstream.URL)
		case "/audio/ep1":
			fmt.Fprintf(w, `{"playUrl":"%s/media/ep1.mp3"}`, upstream.URL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	apiSrv, repo, adminTok, readerTok := setupPerfAPIServer(t, []string{strings.TrimPrefix(upstream.URL, "http://")}, 0, time.Minute)
	seedChapterSource(t, repo, upstream, "src_audit_c", "/book/empty")

	// S7-01: HTTP 200 empty chapter retries and fails (never 201 Created).
	respEmpty := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/import", http.MethodPost, adminTok, map[string]any{
		"sourceId": "src_audit_c",
		"bookUrl":  upstream.URL + "/book/empty",
	})
	_, _ = io.ReadAll(respEmpty.Body)
	respEmpty.Body.Close()
	require.GreaterOrEqual(t, respEmpty.StatusCode, 400)
	require.Equal(t, int32(5), emptyChHits.Load(), "empty chapter must be retried exactly 5 attempts (no 3x3=9 amplification)")

	// S7-02: non-admin rejected BEFORE runDeduped even while admin rescrape is in flight.
	impRace := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/import", http.MethodPost, adminTok, map[string]any{
		"sourceId": "src_audit_c",
		"bookUrl":  upstream.URL + "/book/race",
	})
	var raceOut map[string]any
	require.NoError(t, json.NewDecoder(impRace.Body).Decode(&raceOut))
	impRace.Body.Close()
	require.Equal(t, http.StatusCreated, impRace.StatusCode)
	workID := raceOut["workId"].(string)

	blockRescrape.Store(true)
	var wg sync.WaitGroup
	var readerStatus int
	wg.Add(2)
	go func() {
		defer wg.Done()
		r := doBearerJSON(t, apiSrv.URL+"/api/v1/works/"+workID+"/rescrape", http.MethodPost, adminTok, nil)
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
	}()
	<-started
	go func() {
		defer wg.Done()
		rr := doBearerJSON(t, apiSrv.URL+"/api/v1/works/"+workID+"/rescrape", http.MethodPost, readerTok, nil)
		readerStatus = rr.StatusCode
		_, _ = io.Copy(io.Discard, rr.Body)
		rr.Body.Close()
	}()
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	require.Equal(t, http.StatusForbidden, readerStatus)

	// S7-03/E1-02: audio manifest, resolve, and switch-source enforce ownership/admin auth.
	_, err := repo.UpsertSource(context.Background(), legado.BookSource{
		SourceID:       "aud_audit_c",
		BookSourceURL:  upstream.URL + "#aud",
		BookSourceName: "aud_audit_c",
		BookSourceType: legado.SourceTypeAudio,
		Enabled:        true,
		IsTrusted:      true,
		RuleBookInfo:   &legado.BookInfoRule{Name: "$.name", Author: "$.author", TocURL: "$.tocUrl"},
		RuleToc:        &legado.TocRule{ChapterList: "$.chapters[*]", ChapterName: "$.title", ChapterURL: "$.url"},
		RuleContent:    &legado.ContentRule{Content: "$.playUrl"},
	}, true)
	require.NoError(t, err)
	impAud := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/import", http.MethodPost, adminTok, map[string]any{
		"sourceId": "aud_audit_c",
		"bookUrl":  upstream.URL + "/audio/book",
	})
	var audOut map[string]any
	require.NoError(t, json.NewDecoder(impAud.Body).Decode(&audOut))
	impAud.Body.Close()
	require.Equal(t, http.StatusCreated, impAud.StatusCode)
	audWorkID := audOut["workId"].(string)

	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/works/" + audWorkID + "/audio", nil},
		{http.MethodPost, "/api/v1/works/" + audWorkID + "/audio/chapters/0/resolve", map[string]any{}},
		{http.MethodPost, "/api/v1/works/" + audWorkID + "/audio/switch-source", map[string]any{"sourceId": "aud_audit_c", "bookUrl": upstream.URL + "/audio/book"}},
	} {
		r := doBearerJSON(t, apiSrv.URL+tc.path, tc.method, readerTok, tc.body)
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
		require.Equal(t, http.StatusForbidden, r.StatusCode, "reader must not access admin-only/unowned audio endpoint %s", tc.path)
	}

	// S7-14 & BR-XST-005: login-action rejects arbitrary JS, accepts actionIndex & declared button action.
	srcLogin, err := repo.UpsertSource(context.Background(), legado.BookSource{
		SourceID:       "login_audit_c",
		BookSourceURL:  "https://example.com",
		BookSourceName: "login_audit_c",
		Enabled:        true,
		LoginUI:        `[{"name":"正常登录","type":"button","action":"'DECLARED_OK'"}]`,
	}, false)
	require.NoError(t, err)

	rArb := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/sources/"+srcLogin.SourceID+"/login-action", http.MethodPost, adminTok, map[string]any{
		"action": "'ARBITRARY_JS'",
	})
	_, _ = io.Copy(io.Discard, rArb.Body)
	rArb.Body.Close()
	require.Equal(t, http.StatusBadRequest, rArb.StatusCode)

	rIdx := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/sources/"+srcLogin.SourceID+"/login-action", http.MethodPost, adminTok, map[string]any{
		"actionIndex": 0,
	})
	idxBody, _ := io.ReadAll(rIdx.Body)
	rIdx.Body.Close()
	require.Equal(t, http.StatusOK, rIdx.StatusCode, string(idxBody))
	require.Contains(t, string(idxBody), "DECLARED_OK")
}
