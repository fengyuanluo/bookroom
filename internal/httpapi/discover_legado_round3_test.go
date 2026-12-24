package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/auth"
	"bookroom/internal/config"
	"bookroom/internal/httpapi"
	"bookroom/internal/kosync"
	"bookroom/internal/legado"
	"bookroom/internal/legado/domain"
	"bookroom/internal/legadoworker"
	"bookroom/internal/library"
	"bookroom/internal/opds"
	"bookroom/internal/readest"
	"bookroom/internal/serial"
	"bookroom/internal/stats"
	"bookroom/internal/store"
)

// TestLegadoRuleSubTrustPartialBatchImportAndTruncated400 covers Round 3 #18 + Round 4 E & I:
//   - Admin explicitly setting isTrusted=false on a trusted-host RuleSub is respected (never overwritten to true)
//   - Batch source import parses element-by-element, saving valid rules while returning per-item errors with original indices
//   - Valid JSON carrying an oversized schema-violating 400KB field value is truncated by kin-openapi error handling (<2KB response)
func TestLegadoRuleSubTrustPartialBatchImportAndTruncated400(t *testing.T) {
	e := newEnv(t, envOptions{trustedHosts: []string{"trusted.internal:8080"}})

	// 1. Explicit isTrusted=false on a trusted host MUST stay false.
	var subFalse struct {
		ID        string `json:"id"`
		IsTrusted bool   `json:"isTrusted"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/rule-subs", e.admin, map[string]any{
		"name":      "Untrusted Even On Trusted Host",
		"url":       "http://trusted.internal:8080/sources.json",
		"isTrusted": false,
	}), http.StatusCreated, &subFalse)
	require.False(t, subFalse.IsTrusted, "explicit isTrusted=false must not be overridden by trustedHosts")

	// Explicit isTrusted=true on a trusted host succeeds.
	var subTrue struct {
		ID        string `json:"id"`
		IsTrusted bool   `json:"isTrusted"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/rule-subs", e.admin, map[string]any{
		"name":      "Trusted On Trusted Host",
		"url":       "http://trusted.internal:8080/sources2.json",
		"isTrusted": true,
	}), http.StatusCreated, &subTrue)
	require.True(t, subTrue.IsTrusted)

	// 2. Partial batch import: 2 valid sources + 2 invalid sources (missing URL & unsupported image type=2).
	batchRaw := `[
		{"bookSourceName":"Valid Text","bookSourceUrl":"https://valid-text.example.com","bookSourceType":0,"enabled":true},
		{"bookSourceName":"Broken Type","bookSourceUrl":"https://image.example.com","bookSourceType":2,"enabled":true},
		{"bookSourceName":"Missing URL","bookSourceType":0,"enabled":true},
		{"bookSourceName":"Valid File","bookSourceUrl":"https://valid-file.example.com","bookSourceType":3,"enabled":true}
	]`
	parsed, pErrs, perr := legado.ParseBookSourcesPartial([]byte(batchRaw))
	require.NoError(t, perr)
	require.Len(t, parsed, 2)
	require.Len(t, pErrs, 2)
	require.Equal(t, 0, parsed[0].OrigIndex, "first valid item must preserve original index 0")
	require.Equal(t, 3, parsed[1].OrigIndex, "second valid item after 2 filtered invalid items must preserve original index 3")

	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/legado/sources", strings.NewReader(batchRaw))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(respBody))

	var importResp struct {
		Imported int `json:"imported"`
		Failed   int `json:"failed"`
		Errors   []struct {
			Index int    `json:"index"`
			Name  string `json:"name"`
			Error string `json:"error"`
		} `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(respBody, &importResp))
	require.Equal(t, 2, importResp.Imported, "valid sources must still be imported despite invalid siblings")
	require.Equal(t, 2, importResp.Failed)
	require.Len(t, importResp.Errors, 2)
	require.Equal(t, 1, importResp.Errors[0].Index)
	require.Equal(t, 2, importResp.Errors[1].Index)

	// 3. Valid 400KB JSON array violating POST /api/v1/legado/sources's oneOf schema
	// ("bookSourceType" expects integer, given string) causes kin-openapi to generate a >400KB
	// validation error echoing the offending value — proving truncateErrorDetail actually fires!
	hugeSchemaViolation, err := json.Marshal([]map[string]any{{
		"bookSourceName":    "Huge Schema Violation",
		"bookSourceUrl":     "https://example.com/huge",
		"bookSourceType":    "not-an-integer",
		"bookSourceComment": strings.Repeat("X", 400*1024),
	}})
	require.NoError(t, err)
	require.Greater(t, len(hugeSchemaViolation), 400*1024)

	badReq, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/legado/sources", bytes.NewReader(hugeSchemaViolation))
	require.NoError(t, err)
	badReq.Header.Set("Authorization", "Bearer "+e.admin)
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	require.NoError(t, err)
	badBody, err := io.ReadAll(badResp.Body)
	require.NoError(t, badResp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, badResp.StatusCode)
	require.Less(t, len(badBody), 2048, "400 schema validation error must truncate oversized field values instead of echoing 400KB")
	require.Contains(t, string(badBody), "… (truncated)")
}

// TestHTTPDiscoverProblemJSONPassthrough verifies Round 4 Item E:
// RFC 9457 application/problem+json errors (e.g. quota_exhausted 429) from trusted BookRoom-Search
// sources propagate cleanly through both SSE /api/v1/discover/search and REST /api/v1/discover/book.
func TestHTTPDiscoverProblemJSONPassthrough(t *testing.T) {
	ctx := context.Background()

	var searchSrv *httptest.Server
	searchSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sources.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]legado.BookSource{{
				BookSourceURL:   searchSrv.URL + "/c/zlib",
				BookSourceName:  "BookRoom-Search · Z-Library",
				BookSourceGroup: "BookRoom-Search",
				BookSourceType:  legado.SourceTypeFile,
				Enabled:         true,
				SearchURL:       searchSrv.URL + "/c/zlib/search?key={{key}}&page={{page}}",
				RuleSearch:      &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", BookURL: "$.bookUrl"},
				RuleBookInfo:    &legado.BookInfoRule{Name: "$.name", DownloadURLs: "$.downloadUrls[*]"},
			}})
		case "/c/zlib/search", "/c/zlib/book":
			w.Header().Set("Content-Type", "application/problem+json; charset=utf-8")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"type":"https://bookroom.dev/problems/quota_exhausted","title":"Too Many Requests","status":429,"code":"quota_exhausted","detail":"zlib daily quota exhausted","remediation":"add another credential"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer searchSrv.Close()

	su, err := url.Parse(searchSrv.URL)
	require.NoError(t, err)
	trusted := []string{su.Host}

	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	lib, err := library.New(st, dataDir, 64<<20, false)
	require.NoError(t, err)
	storage, err := readest.NewStorage(st, lib, dataDir, "storage-secret-0123456789abcdef0123456789")
	require.NoError(t, err)
	authSvc := auth.New(st, "jwt-secret-0123456789abcdef0123456789abcdef", time.Hour, 24*time.Hour, nil)
	t.Cleanup(authSvc.Close)
	_, err = authSvc.CreateUser(ctx, "admin", "secretpass123", "admin@example.com", true)
	require.NoError(t, err)

	sup := legadoworker.NewSupervisor(legadoworker.Options{
		Args:         []string{"-test.run=^TestPhase0HelperWorker$"},
		ExtraEnv:     []string{"BOOKROOM_HTTPAPI_TEST_WORKER=1"},
		TrustedHosts: trusted,
		MemLimitMiB:  128,
		HardRSSMiB:   256,
		PollInterval: 30 * time.Millisecond,
	})
	t.Cleanup(sup.Close)

	repo := legado.NewRepo(st, trusted)
	srv, err := httpapi.New(httpapi.Deps{
		Cfg: &config.Config{
			DataDir:            dataDir,
			MaxUpload:          64 << 20,
			TrustedSourceHosts: trusted,
		},
		Store: st, Auth: authSvc, Lib: lib,
		Sync: readest.NewSync(st), Storage: storage,
		Replicas: readest.NewReplicas(st), Vocabulary: readest.NewVocabulary(st),
		Kosync: kosync.New(st), OPDS: &opds.Catalog{Lib: lib},
		Stats: stats.New(st), Legado: repo,
		Worker: sup, Serial: serial.New(st, dataDir),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "round4-test",
	})
	require.NoError(t, err)
	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	// Login to get Bearer JWT.
	loginResp, err := http.Post(apiSrv.URL+"/api/v1/auth/login", "application/json",
		bytes.NewBufferString(`{"username":"admin","password":"secretpass123"}`))
	require.NoError(t, err)
	var tokResp struct {
		AccessToken string `json:"accessToken"`
	}
	require.NoError(t, json.NewDecoder(loginResp.Body).Decode(&tokResp))
	_ = loginResp.Body.Close()

	// Register trusted RuleSub & refresh so BookRoom holds the trusted zlib source.
	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:      "Trusted Search",
		URL:       searchSrv.URL + "/sources.json",
		IsTrusted: true,
	})
	require.NoError(t, err)
	refRes, err := repo.RefreshRuleSub(ctx, sub.ID, sup.FetchRuleSub)
	require.NoError(t, err)
	require.Equal(t, 1, refRes.Imported)
	sources, err := repo.ListSources(ctx, true)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	srcID := sources[0].SourceID

	// 1. SSE /api/v1/discover/search MUST emit a structured source_error event carrying quota_exhausted.
	sReq, _ := http.NewRequest(http.MethodGet, apiSrv.URL+"/api/v1/discover/search?q=Dune&sourceId="+url.QueryEscape(srcID), nil)
	sReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	sResp, err := http.DefaultClient.Do(sReq)
	require.NoError(t, err)
	sseBody, err := io.ReadAll(sResp.Body)
	_ = sResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, sResp.StatusCode)
	require.Contains(t, string(sseBody), "quota_exhausted")
	require.Contains(t, string(sseBody), "zlib daily quota exhausted")

	// 2. REST POST /api/v1/legado/sources/{sourceId}/test MUST propagate HTTP 429 and quota_exhausted to the HTTP client.
	tReq, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/api/v1/legado/sources/"+url.PathEscape(srcID)+"/test", bytes.NewBufferString(`{"query":"Dune"}`))
	tReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	tReq.Header.Set("Content-Type", "application/json")
	tResp, err := http.DefaultClient.Do(tReq)
	require.NoError(t, err)
	tBody, err := io.ReadAll(tResp.Body)
	_ = tResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusTooManyRequests, tResp.StatusCode, string(tBody))
	require.Contains(t, string(tBody), "quota_exhausted")
	require.Contains(t, string(tBody), "zlib daily quota exhausted")
}

// Regression test for Round 5 Item #7:
// POST /api/v1/legado/sources/{sourceId}/login-action must persist state changes strictly via
// Supervisor's OnStateChange delta callback (never overwriting with a full snapshot), so:
//   - variable and cookie deletions actually persist to SQLite
//   - untouched bookVar:* rows in legado_book_vars keep their original updated_at LRU timestamps
func TestRunLegadoLoginActionUsesDeltaPreservesBookVarsLRUAndDeletions(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	lib, err := library.New(st, dataDir, 64<<20, false)
	require.NoError(t, err)
	storage, err := readest.NewStorage(st, lib, dataDir, "storage-secret-0123456789abcdef0123456789")
	require.NoError(t, err)
	authSvc := auth.New(st, "jwt-secret-0123456789abcdef0123456789abcdef", time.Hour, 24*time.Hour, nil)
	t.Cleanup(authSvc.Close)
	_, err = authSvc.CreateUser(ctx, "admin", "secretpass123", "admin@example.com", true)
	require.NoError(t, err)

	repo := legado.NewRepo(st, nil)
	sup := legadoworker.NewSupervisor(legadoworker.Options{
		Args:         []string{"-test.run=^TestPhase0HelperWorker$"},
		ExtraEnv:     []string{"BOOKROOM_HTTPAPI_TEST_WORKER=1"},
		MemLimitMiB:  128,
		HardRSSMiB:   256,
		PollInterval: 30 * time.Millisecond,
		OnStateChange: func(cbCtx context.Context, sourceID string, delta legado.SourceState) {
			_ = repo.UpdateSourceState(cbCtx, sourceID, delta)
		},
	})
	t.Cleanup(sup.Close)

	srv, err := httpapi.New(httpapi.Deps{
		Cfg: &config.Config{
			DataDir:   dataDir,
			MaxUpload: 64 << 20,
		},
		Store: st, Auth: authSvc, Lib: lib,
		Sync: readest.NewSync(st), Storage: storage,
		Replicas: readest.NewReplicas(st), Vocabulary: readest.NewVocabulary(st),
		Kosync: kosync.New(st), OPDS: &opds.Catalog{Lib: lib},
		Stats: stats.New(st), Legado: repo,
		Worker: sup, Serial: serial.New(st, dataDir),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "round5-test",
	})
	require.NoError(t, err)
	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	loginResp, err := http.Post(apiSrv.URL+"/api/v1/auth/login", "application/json",
		bytes.NewBufferString(`{"username":"admin","password":"secretpass123"}`))
	require.NoError(t, err)
	var tokResp struct {
		AccessToken string `json:"accessToken"`
	}
	require.NoError(t, json.NewDecoder(loginResp.Body).Decode(&tokResp))
	_ = loginResp.Body.Close()

	src, err := repo.UpsertSource(ctx, legado.BookSource{
		SourceID:       "src_login_delta",
		BookSourceURL:  "https://login-delta.example.com",
		BookSourceName: "LoginDelta",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		LoginUI:        `[{"name":"清理","type":"button","action":"source.removeVariable(); cookie.removeCookie(baseUrl); source.put('fresh', 'yes'); 'done'"}]`,
	}, false)
	require.NoError(t, err)

	// Seed cookies, sourceVariable, and two ordered bookVar:* rows.
	require.NoError(t, repo.UpdateSourceState(ctx, src.SourceID, legado.SourceState{
		Cookies: map[string]string{"login-delta.example.com": "old_ck=1"},
		Variables: map[string]string{
			domain.VariableNameSourceVariable: "old_sv",
			"bookVar:https://example.com/b/1": "v1",
			"bookVar:https://example.com/b/2": "v2",
		},
	}))

	readBookVarTimestamps := func() map[string]int64 {
		rows, qerr := st.R.QueryContext(ctx, `SELECT book_url, updated_at FROM legado_book_vars WHERE source_id = ?`, src.SourceID)
		require.NoError(t, qerr)
		defer rows.Close()
		out := map[string]int64{}
		for rows.Next() {
			var u string
			var ts int64
			require.NoError(t, rows.Scan(&u, &ts))
			out[u] = ts
		}
		require.NoError(t, rows.Err())
		return out
	}
	beforeTS := readBookVarTimestamps()
	require.Len(t, beforeTS, 2)
	time.Sleep(5 * time.Millisecond)

	// Invoke login-action that deletes sourceVariable and cookie, and sets a new user variable.
	actPayload := `{"infoMap":{},"action":"source.removeVariable(); cookie.removeCookie(baseUrl); source.put('fresh', 'yes'); 'done'"}`
	req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/api/v1/legado/sources/"+url.PathEscape(src.SourceID)+"/login-action", bytes.NewBufferString(actPayload))
	req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.Contains(t, string(body), `"done"`)

	reloaded, err := repo.GetSource(ctx, src.SourceID)
	require.NoError(t, err)
	require.NotContains(t, reloaded.Variables, domain.VariableNameSourceVariable, "login-action variable deletion must persist via delta")
	require.Equal(t, "yes", reloaded.Variables[domain.VariableNameUserPrefix+"fresh"])
	require.Empty(t, reloaded.Cookies, "login-action cookie deletion must persist via delta")
	require.Equal(t, "v1", reloaded.Variables["bookVar:https://example.com/b/1"])
	require.Equal(t, "v2", reloaded.Variables["bookVar:https://example.com/b/2"])

	afterTS := readBookVarTimestamps()
	require.Equal(t, beforeTS, afterTS, "untouched legado_book_vars updated_at timestamps must not be disturbed by login-action")
}

// Verifies lazy/cached ExploreKinds loading in GetDiscoverCatalog + GET /api/v1/discover/sources/{sourceId}/kinds
// and RuleSub defaultEnabled=false over the OpenAPI HTTP layer.
func TestDiscoverCatalogLazyKindsAndRuleSubDefaultEnabled(t *testing.T) {
	ctx := context.Background()
	var slowCalls atomic.Int32
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow-explore":
			slowCalls.Add(1)
			time.Sleep(150 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"title":"热榜","url":"/hot","type":"url"}]`)
		case "/sub.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[
				{"bookSourceName":"Ext One","bookSourceUrl":"https://ext-1.example.com","bookSourceType":0,"enabled":true},
				{"bookSourceName":"Ext Two","bookSourceUrl":"https://ext-2.example.com","bookSourceType":0,"enabled":true}
			]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer slowSrv.Close()

	su, err := url.Parse(slowSrv.URL)
	require.NoError(t, err)
	trusted := []string{su.Host}

	dataDir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dataDir, "bookroom.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	lib, err := library.New(st, dataDir, 64<<20, false)
	require.NoError(t, err)
	storage, err := readest.NewStorage(st, lib, dataDir, "storage-secret-0123456789abcdef0123456789")
	require.NoError(t, err)
	authSvc := auth.New(st, "jwt-secret-0123456789abcdef0123456789abcdef", time.Hour, 24*time.Hour, nil)
	t.Cleanup(authSvc.Close)
	_, err = authSvc.CreateUser(ctx, "admin", "secretpass123", "admin@example.com", true)
	require.NoError(t, err)

	repo := legado.NewRepo(st, trusted)
	sup := legadoworker.NewSupervisor(legadoworker.Options{
		Args:         []string{"-test.run=^TestPhase0HelperWorker$"},
		ExtraEnv:     []string{"BOOKROOM_HTTPAPI_TEST_WORKER=1"},
		TrustedHosts: trusted,
		MemLimitMiB:  128,
		HardRSSMiB:   256,
		PollInterval: 30 * time.Millisecond,
	})
	t.Cleanup(sup.Close)

	srv, err := httpapi.New(httpapi.Deps{
		Cfg: &config.Config{
			DataDir:            dataDir,
			MaxUpload:          64 << 20,
			TrustedSourceHosts: trusted,
		},
		Store: st, Auth: authSvc, Lib: lib,
		Sync: readest.NewSync(st), Storage: storage,
		Replicas: readest.NewReplicas(st), Vocabulary: readest.NewVocabulary(st),
		Kosync: kosync.New(st), OPDS: &opds.Catalog{Lib: lib},
		Stats: stats.New(st), Legado: repo,
		Worker: sup, Serial: serial.New(st, dataDir),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "lazy-kinds-test",
	})
	require.NoError(t, err)
	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	loginResp, err := http.Post(apiSrv.URL+"/api/v1/auth/login", "application/json",
		bytes.NewBufferString(`{"username":"admin","password":"secretpass123"}`))
	require.NoError(t, err)
	var tokResp struct {
		AccessToken string `json:"accessToken"`
	}
	require.NoError(t, json.NewDecoder(loginResp.Body).Decode(&tokResp))
	_ = loginResp.Body.Close()

	doAuth := func(method, path string, body any) *http.Response {
		var rd io.Reader
		if body != nil {
			b, merr := json.Marshal(body)
			require.NoError(t, merr)
			rd = bytes.NewReader(b)
		}
		req, rerr := http.NewRequest(method, apiSrv.URL+path, rd)
		require.NoError(t, rerr)
		req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, derr := http.DefaultClient.Do(req)
		require.NoError(t, derr)
		return resp
	}

	// Seed 1 static source + 8 dynamic @js sources (> exploreKindsCatalogEagerLimit=6).
	_, err = repo.UpsertSource(ctx, legado.BookSource{
		SourceID:       "src_static",
		BookSourceURL:  "https://static.example.com",
		BookSourceName: "Static Explore",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		EnabledExplore: true,
		ExploreURL:     "玄幻::/xuanhuan\n都市::/dushi",
	}, false)
	require.NoError(t, err)

	var firstDynID string
	for i := 0; i < 8; i++ {
		s, serr := repo.UpsertSource(ctx, legado.BookSource{
			SourceID:       fmt.Sprintf("src_dyn_%d", i),
			BookSourceURL:  fmt.Sprintf("https://dyn-%d.example.com", i),
			BookSourceName: fmt.Sprintf("Dyn %d", i),
			BookSourceType: legado.SourceTypeText,
			Enabled:        true,
			EnabledExplore: true,
			ExploreURL:     fmt.Sprintf("@js: JSON.stringify([{title:'排行榜-%d',url:'/rank-%d?n='+Math.random().toString(36).slice(2),type:'url'}])", i, i),
		}, false)
		require.NoError(t, serr)
		if i == 0 {
			firstDynID = s.SourceID
		}
	}

	// Also seed 1 trusted dynamic source targeting slowSrv -> MUST still warm concurrently via catalog.
	trustedDyn, err := repo.UpsertSource(ctx, legado.BookSource{
		SourceID:       "src_trusted_dyn",
		BookSourceURL:  slowSrv.URL + "/trusted",
		BookSourceName: "Trusted Dyn",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		EnabledExplore: true,
		IsTrusted:      true,
		ExploreURL:     fmt.Sprintf("@js: java.ajax(%q); JSON.stringify([{title:'受信榜单',url:'/trusted-rank',type:'url'}])", slowSrv.URL+"/slow-explore"),
	}, true)
	require.NoError(t, err)
	require.True(t, trustedDyn.IsTrusted)

	// 1. Catalog must NOT eagerly evaluate >6 untrusted dynamic @js sources, while trusted dynamic sources still warm.
	var cat struct {
		Sources []struct {
			ID             string               `json:"id"`
			EnabledExplore bool                 `json:"enabledExplore"`
			NeedsKindsLoad bool                 `json:"needsKindsLoad"`
			Kinds          []legado.ExploreKind `json:"kinds"`
		} `json:"sources"`
	}
	rCat := doAuth(http.MethodGet, "/api/v1/discover/catalog", nil)
	require.Equal(t, http.StatusOK, rCat.StatusCode)
	require.NoError(t, json.NewDecoder(rCat.Body).Decode(&cat))
	_ = rCat.Body.Close()
	require.Equal(t, int32(1), slowCalls.Load(), "catalog must warm trusted dynamic source while deferring >6 untrusted dynamic sources")

	byID := map[string]int{}
	for idx, src := range cat.Sources {
		byID[src.ID] = idx
	}
	require.Contains(t, byID, "library")
	staticSrc := cat.Sources[byID["src_static"]]
	require.False(t, staticSrc.NeedsKindsLoad)
	require.Len(t, staticSrc.Kinds, 2, "static exploreUrl must parse in-process during /catalog")

	tSrc := cat.Sources[byID["src_trusted_dyn"]]
	require.False(t, tSrc.NeedsKindsLoad)
	require.Len(t, tSrc.Kinds, 1)

	dyn0 := cat.Sources[byID[firstDynID]]
	require.True(t, dyn0.EnabledExplore)
	require.True(t, dyn0.NeedsKindsLoad)
	require.Empty(t, dyn0.Kinds)

	// 2. Lazy endpoint evaluates single source on demand and warms catalog cache.
	var kindsResp struct {
		SourceID string               `json:"sourceId"`
		Kinds    []legado.ExploreKind `json:"kinds"`
	}
	rKinds1 := doAuth(http.MethodGet, "/api/v1/discover/sources/"+firstDynID+"/kinds", nil)
	require.Equal(t, http.StatusOK, rKinds1.StatusCode)
	require.NoError(t, json.NewDecoder(rKinds1.Body).Decode(&kindsResp))
	_ = rKinds1.Body.Close()
	require.Equal(t, firstDynID, kindsResp.SourceID)
	require.Len(t, kindsResp.Kinds, 1)
	require.Equal(t, "排行榜-0", kindsResp.Kinds[0].Title)
	firstNonceURL := kindsResp.Kinds[0].URL

	// Second call hits warm cache without re-running worker JS unless ?refresh=true.
	rKinds2 := doAuth(http.MethodGet, "/api/v1/discover/sources/"+firstDynID+"/kinds", nil)
	require.Equal(t, http.StatusOK, rKinds2.StatusCode)
	require.NoError(t, json.NewDecoder(rKinds2.Body).Decode(&kindsResp))
	_ = rKinds2.Body.Close()
	require.Equal(t, firstNonceURL, kindsResp.Kinds[0].URL, "cached lazy kinds must not re-run worker JS")

	var cat2 struct {
		Sources []struct {
			ID             string               `json:"id"`
			EnabledExplore bool                 `json:"enabledExplore"`
			NeedsKindsLoad bool                 `json:"needsKindsLoad"`
			Kinds          []legado.ExploreKind `json:"kinds"`
		} `json:"sources"`
	}
	rCat2 := doAuth(http.MethodGet, "/api/v1/discover/catalog", nil)
	require.Equal(t, http.StatusOK, rCat2.StatusCode)
	require.NoError(t, json.NewDecoder(rCat2.Body).Decode(&cat2))
	_ = rCat2.Body.Close()
	for _, s := range cat2.Sources {
		if s.ID == firstDynID {
			require.False(t, s.NeedsKindsLoad)
			require.Len(t, s.Kinds, 1)
			require.Equal(t, firstNonceURL, s.Kinds[0].URL)
		}
	}

	// Patch invalidates cache for that source, and ?refresh=true bypasses warm cache.
	rPatch := doAuth(http.MethodPatch, "/api/v1/legado/sources/"+firstDynID, map[string]any{"customOrder": 5})
	require.Equal(t, http.StatusOK, rPatch.StatusCode)
	_ = rPatch.Body.Close()

	rKinds3 := doAuth(http.MethodGet, "/api/v1/discover/sources/"+firstDynID+"/kinds", nil)
	require.Equal(t, http.StatusOK, rKinds3.StatusCode)
	require.NoError(t, json.NewDecoder(rKinds3.Body).Decode(&kindsResp))
	_ = rKinds3.Body.Close()
	require.NotEqual(t, firstNonceURL, kindsResp.Kinds[0].URL, "PATCH must invalidate cached kinds")
	afterPatchURL := kindsResp.Kinds[0].URL

	rKindsForce := doAuth(http.MethodGet, "/api/v1/discover/sources/"+firstDynID+"/kinds?refresh=true", nil)
	require.Equal(t, http.StatusOK, rKindsForce.StatusCode)
	require.NoError(t, json.NewDecoder(rKindsForce.Body).Decode(&kindsResp))
	_ = rKindsForce.Body.Close()
	require.NotEqual(t, afterPatchURL, kindsResp.Kinds[0].URL, "?refresh=true must bypass warm cache")

	// 3. RuleSub with defaultEnabled=false imports new sources as disabled.
	var createdSub struct {
		ID             string `json:"id"`
		DefaultEnabled *bool  `json:"defaultEnabled"`
	}
	rSub := doAuth(http.MethodPost, "/api/v1/legado/rule-subs", map[string]any{
		"name":           "Disabled By Default",
		"url":            slowSrv.URL + "/sub.json",
		"type":           0,
		"isTrusted":      true,
		"defaultEnabled": false,
	})
	require.Equal(t, http.StatusCreated, rSub.StatusCode)
	require.NoError(t, json.NewDecoder(rSub.Body).Decode(&createdSub))
	_ = rSub.Body.Close()
	require.NotNil(t, createdSub.DefaultEnabled)
	require.False(t, *createdSub.DefaultEnabled)

	rRef := doAuth(http.MethodPost, "/api/v1/legado/rule-subs/"+createdSub.ID+"/refresh", nil)
	require.Equal(t, http.StatusOK, rRef.StatusCode)
	_ = rRef.Body.Close()

	var listResp struct {
		Items []legado.BookSource `json:"items"`
	}
	rList := doAuth(http.MethodGet, "/api/v1/legado/sources", nil)
	require.Equal(t, http.StatusOK, rList.StatusCode)
	require.NoError(t, json.NewDecoder(rList.Body).Decode(&listResp))
	_ = rList.Body.Close()
	foundDisabled := 0
	for _, item := range listResp.Items {
		if item.SubID == createdSub.ID {
			foundDisabled++
			require.False(t, item.Enabled, "newly imported sources from defaultEnabled=false sub must start disabled")
			require.False(t, item.IsTrusted, "non-whitelisted external source URLs must never inherit trust")
		}
	}
	require.Equal(t, 2, foundDisabled)
}
