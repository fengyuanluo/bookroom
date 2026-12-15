package httpapi_test

import (
	"bufio"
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
	"bookroom/internal/legadoworker"
	"bookroom/internal/library"
	"bookroom/internal/opds"
	"bookroom/internal/readest"
	"bookroom/internal/serial"
	"bookroom/internal/stats"
	"bookroom/internal/store"
)

func setupPerfAPIServer(
	t *testing.T,
	trusted []string,
	maxSearchSources int,
	searchTimeout time.Duration,
	tweaks ...func(*httpapi.Deps),
) (*httptest.Server, *legado.Repo, string, string) {
	t.Helper()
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
	_, err = authSvc.CreateUser(ctx, "reader", "secretpass123", "reader@example.com", false)
	require.NoError(t, err)

	repo := legado.NewRepo(st, trusted)
	sup := legadoworker.NewSupervisor(legadoworker.Options{
		Args:         []string{"-test.run=^TestPhase0HelperWorker$"},
		ExtraEnv:     []string{"BOOKROOM_HTTPAPI_TEST_WORKER=1"},
		TrustedHosts: trusted,
		MemLimitMiB:  128,
		// Match the production hard-RSS default (512 MiB): the default 16-way source
		// concurrency needs headroom for 16 concurrent Goja runtimes.
		HardRSSMiB:   512,
		PollInterval: 30 * time.Millisecond,
	})
	t.Cleanup(sup.Close)
	_, pingErr := sup.Ping(ctx)
	require.NoError(t, pingErr)

	deps := httpapi.Deps{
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
		Log:                      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Version:                  "perf-test",
		DiscoverSearchMaxSources: maxSearchSources,
		DiscoverSearchTimeout:    searchTimeout,
	}
	for _, tweak := range tweaks {
		tweak(&deps)
	}
	srv, err := httpapi.New(deps)
	require.NoError(t, err)
	apiSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(apiSrv.Close)

	login := func(user string) string {
		resp, lerr := http.Post(apiSrv.URL+"/api/v1/auth/login", "application/json",
			bytes.NewBufferString(fmt.Sprintf(`{"username":%q,"password":"secretpass123"}`, user)))
		require.NoError(t, lerr)
		defer resp.Body.Close()
		var tok struct {
			AccessToken string `json:"accessToken"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&tok))
		require.NotEmpty(t, tok.AccessToken)
		return tok.AccessToken
	}

	return apiSrv, repo, login("admin"), login("reader")
}

func doBearerJSON(t *testing.T, urlStr, method, token string, body any) *http.Response {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, urlStr, rd)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

func TestDiscoverCatalogStaticDeferThresholdNegativeCacheKeyAndAdminRefresh(t *testing.T) {
	ctx := context.Background()
	var dynErrCalls atomic.Int32
	var dynKeyCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/broken-explore":
			dynErrCalls.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		case "/keyed-explore":
			n := dynKeyCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `[{"title":"排行-%d","url":"/rank-%d","type":"url"}]`, n, n)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	apiSrv, repo, adminTok, userTok := setupPerfAPIServer(t, []string{u.Host}, 32, 5*time.Second)

	// 1. Seed 26 enabled static sources (> exploreKindsCatalogStaticDeferThreshold = 24)
	for i := 0; i < 26; i++ {
		_, err = repo.UpsertSource(ctx, legado.BookSource{
			SourceID:       fmt.Sprintf("src_stat_%02d", i),
			BookSourceURL:  fmt.Sprintf("https://static-%02d.example.com", i),
			BookSourceName: fmt.Sprintf("Static %02d", i),
			BookSourceType: legado.SourceTypeText,
			Enabled:        true,
			EnabledExplore: true,
			ExploreURL:     "玄幻::/xuanhuan\n都市::/dushi",
		}, false)
		require.NoError(t, err)
	}

	// 2. Seed 1 trusted broken dynamic source (tests negative caching) + 1 working dynamic source (tests jsLib/header cache key)
	_, err = repo.UpsertSource(ctx, legado.BookSource{
		SourceID:       "src_broken_dyn",
		BookSourceURL:  upstream.URL + "/broken",
		BookSourceName: "Broken Dyn",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		EnabledExplore: true,
		IsTrusted:      true,
		ExploreURL:     fmt.Sprintf("@js: java.ajax(%q); result", upstream.URL+"/broken-explore"),
	}, true)
	require.NoError(t, err)

	keyedSrc, err := repo.UpsertSource(ctx, legado.BookSource{
		SourceID:       "src_keyed_dyn",
		BookSourceURL:  upstream.URL + "/keyed",
		BookSourceName: "Keyed Dyn",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		EnabledExplore: true,
		IsTrusted:      true,
		JSLib:          "var tag = 'v1';",
		Header:         `{"X-Ver":"1"}`,
		ExploreURL:     fmt.Sprintf("@js: java.ajax(%q)", upstream.URL+"/keyed-explore"),
	}, true)
	require.NoError(t, err)

	// First /catalog call defers ALL 26 static exploreUrls (needsKindsLoad=true, kinds=[])
	// and warms broken+keyed trusted dynamic sources once each.
	rCat := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/catalog", http.MethodGet, userTok, nil)
	require.Equal(t, http.StatusOK, rCat.StatusCode)
	var cat struct {
		Sources []struct {
			ID             string               `json:"id"`
			EnabledExplore bool                 `json:"enabledExplore"`
			NeedsKindsLoad bool                 `json:"needsKindsLoad"`
			Kinds          []legado.ExploreKind `json:"kinds"`
		} `json:"sources"`
	}
	require.NoError(t, json.NewDecoder(rCat.Body).Decode(&cat))
	_ = rCat.Body.Close()

	byID := map[string]int{}
	for idx, s := range cat.Sources {
		byID[s.ID] = idx
	}
	stat0 := cat.Sources[byID["src_stat_00"]]
	require.True(t, stat0.EnabledExplore)
	require.True(t, stat0.NeedsKindsLoad, "static exploreUrl must defer when explore source count > 24")
	require.Empty(t, stat0.Kinds)

	// Lazy /kinds on static source parses cleanly on demand.
	rStatKinds := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/sources/src_stat_00/kinds", http.MethodGet, userTok, nil)
	require.Equal(t, http.StatusOK, rStatKinds.StatusCode)
	var skResp struct {
		Kinds []legado.ExploreKind `json:"kinds"`
	}
	require.NoError(t, json.NewDecoder(rStatKinds.Body).Decode(&skResp))
	_ = rStatKinds.Body.Close()
	require.Len(t, skResp.Kinds, 2)

	// Negative cache prevents /catalog and /kinds from re-calling broken worker upstream!
	errCallsAfterFirst := dynErrCalls.Load()
	require.Equal(t, int32(1), errCallsAfterFirst)
	rCat2 := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/catalog", http.MethodGet, userTok, nil)
	_ = rCat2.Body.Close()
	rBrokenKinds := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/sources/src_broken_dyn/kinds", http.MethodGet, userTok, nil)
	// The worker now classifies the engine's java.ajax failure as script_failed (422) instead of a
	// literal worker_error (502); the negative cache behavior is what this test pins.
	require.Equal(t, http.StatusUnprocessableEntity, rBrokenKinds.StatusCode)
	_ = rBrokenKinds.Body.Close()
	require.Equal(t, errCallsAfterFirst, dynErrCalls.Load(), "negative cache must prevent repeated worker calls")

	// Importing ReplaceRules must NOT flush kindsCache!
	rRep := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/replace-rules", http.MethodPost, adminTok,
		[]map[string]any{{"name": "clean", "pattern": "ad", "replacement": ""}})
	require.Equal(t, http.StatusCreated, rRep.StatusCode)
	_ = rRep.Body.Close()
	keyCallsAfterReplace := dynKeyCalls.Load()
	rKey1 := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/sources/src_keyed_dyn/kinds", http.MethodGet, userTok, nil)
	require.Equal(t, http.StatusOK, rKey1.StatusCode)
	_ = rKey1.Body.Close()
	require.Equal(t, keyCallsAfterReplace, dynKeyCalls.Load(), "ImportLegadoReplaceRules must not purge kindsCache")

	// Updating jsLib invalidates the kinds cache entry even with identical exploreUrl.
	keyedSrc.JSLib = "var tag = 'v2';"
	_, err = repo.UpsertSource(ctx, keyedSrc, true)
	require.NoError(t, err)
	rKey2 := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/sources/src_keyed_dyn/kinds", http.MethodGet, userTok, nil)
	require.Equal(t, http.StatusOK, rKey2.StatusCode)
	_ = rKey2.Body.Close()
	require.Equal(t, keyCallsAfterReplace+1, dynKeyCalls.Load(), "cache key must cover jsLib/header changes")

	// Non-admin user calling ?refresh=true must be denied with 403 Forbidden; admin succeeds.
	rForbidden := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/sources/src_keyed_dyn/kinds?refresh=true", http.MethodGet, userTok, nil)
	require.Equal(t, http.StatusForbidden, rForbidden.StatusCode)
	_ = rForbidden.Body.Close()

	rAdminRef := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/sources/src_keyed_dyn/kinds?refresh=true", http.MethodGet, adminTok, nil)
	require.Equal(t, http.StatusOK, rAdminRef.StatusCode)
	_ = rAdminRef.Body.Close()
	require.Equal(t, keyCallsAfterReplace+2, dynKeyCalls.Load())
}

func TestDiscoverSearchSSEDeltaAndMaxSourcesAndDeadline(t *testing.T) {
	ctx := context.Background()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/slow") {
			time.Sleep(500 * time.Millisecond)
		}
		idx := strings.TrimPrefix(r.URL.Path, "/s")
		idx = strings.TrimPrefix(idx, "/slow")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"items":[{"name":"三体-来自%s","author":"刘慈欣","bookUrl":"%s/book"}]}`, idx, r.URL.Path)
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	// 1. Source cap test: 5 enabled sources, cap = 3 -> searches only 3, emits incremental delta results (1 item per results frame).
	apiSrv, repo, _, userTok := setupPerfAPIServer(t, []string{u.Host}, 3, 5*time.Second)
	for i := 0; i < 5; i++ {
		_, err = repo.UpsertSource(ctx, legado.BookSource{
			SourceID:       fmt.Sprintf("src_cap_%d", i),
			BookSourceURL:  fmt.Sprintf("%s/base/%d", upstream.URL, i),
			BookSourceName: fmt.Sprintf("CapSource-%d", i),
			BookSourceType: legado.SourceTypeText,
			CustomOrder:    i,
			Enabled:        true,
			IsTrusted:      true,
			SearchURL:      fmt.Sprintf("/s%d?q={{key}}", i),
			RuleSearch:     &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", BookURL: "$.bookUrl"},
		}, true)
		require.NoError(t, err)
	}

	resp := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/search?q="+url.QueryEscape("三体"), http.MethodGet, userTok, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	defer resp.Body.Close()

	var resultPayloads []struct {
		SourceID string `json:"sourceId"`
		Delta    bool   `json:"delta"`
		Items    []any  `json:"items"`
	}
	var donePayload struct {
		Total          int  `json:"total"`
		Searched       int  `json:"searched"`
		AvailableTotal int  `json:"availableTotal"`
		Truncated      bool `json:"truncated"`
	}

	sc := bufio.NewScanner(resp.Body)
	curEvent := ""
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ") {
			curEvent = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			raw := strings.TrimPrefix(line, "data: ")
			switch curEvent {
			case "results":
				var p struct {
					SourceID string `json:"sourceId"`
					Delta    bool   `json:"delta"`
					Items    []any  `json:"items"`
				}
				require.NoError(t, json.Unmarshal([]byte(raw), &p))
				resultPayloads = append(resultPayloads, p)
			case "done":
				require.NoError(t, json.Unmarshal([]byte(raw), &donePayload))
			}
		}
	}
	require.NoError(t, sc.Err())
	require.Equal(t, 3, donePayload.Total)
	require.Equal(t, 5, donePayload.AvailableTotal)
	require.True(t, donePayload.Truncated)
	extResultsCount := 0
	for _, rp := range resultPayloads {
		require.True(t, rp.Delta)
		if rp.SourceID != "library" {
			extResultsCount++
			require.Len(t, rp.Items, 1, "each external results SSE frame must contain only its delta hits, never accumulated O(n^2) slices")
		}
	}
	require.Equal(t, 3, extResultsCount)

	// 2. Overall search deadline test: fast source completes while slow source exceeds 180ms overall timeout -> returns partial results + done(truncated=true).
	apiSrv2, repo2, _, userTok2 := setupPerfAPIServer(t, []string{u.Host}, 32, 180*time.Millisecond)
	_, err = repo2.UpsertSource(ctx, legado.BookSource{
		SourceID:       "src_fast",
		BookSourceURL:  upstream.URL + "/base-fast",
		BookSourceName: "FastSource",
		BookSourceType: legado.SourceTypeText,
		CustomOrder:    1,
		Enabled:        true,
		IsTrusted:      true,
		SearchURL:      "/sfast?q={{key}}",
		RuleSearch:     &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", BookURL: "$.bookUrl"},
	}, true)
	require.NoError(t, err)
	_, err = repo2.UpsertSource(ctx, legado.BookSource{
		SourceID:       "src_slow",
		BookSourceURL:  upstream.URL + "/base-slow",
		BookSourceName: "SlowSource",
		BookSourceType: legado.SourceTypeText,
		CustomOrder:    2,
		Enabled:        true,
		IsTrusted:      true,
		SearchURL:      "/slow?q={{key}}",
		RuleSearch:     &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", BookURL: "$.bookUrl"},
	}, true)
	require.NoError(t, err)

	started := time.Now()
	resp2 := doBearerJSON(t, apiSrv2.URL+"/api/v1/discover/search?q="+url.QueryEscape("三体"), http.MethodGet, userTok2, nil)
	require.Equal(t, http.StatusOK, resp2.StatusCode)
	sse2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	require.Less(t, time.Since(started), 2*time.Second)
	require.Contains(t, string(sse2), "src_fast")
	require.Contains(t, string(sse2), `"truncated":true`)
}

func TestDiscoverCatalogColdDynamicTimeoutUnder4500ms(t *testing.T) {
	ctx := context.Background()
	stopUpstream := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(8 * time.Second):
		case <-stopUpstream:
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"title":"Late","url":"/late","type":"url"}]`))
	}))
	t.Cleanup(func() {
		close(stopUpstream)
		upstream.Close()
	})
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	apiSrv, repo, _, userTok := setupPerfAPIServer(t, []string{u.Host}, 32, 5*time.Second)
	_, err = repo.UpsertSource(ctx, legado.BookSource{
		SourceID:       "src_hang_dyn",
		BookSourceURL:  upstream.URL + "/hang",
		BookSourceName: "Hanging Dynamic",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		EnabledExplore: true,
		IsTrusted:      true,
		ExploreURL:     fmt.Sprintf("@js: java.ajax(%q); result", upstream.URL+"/slow-explore"),
	}, true)
	require.NoError(t, err)

	started := time.Now()
	resp := doBearerJSON(t, apiSrv.URL+"/api/v1/discover/catalog", http.MethodGet, userTok, nil)
	elapsed := time.Since(started)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	defer resp.Body.Close()

	require.LessOrEqual(t, elapsed, 4500*time.Millisecond, "cold /catalog warmup must honor 4s budget via DoChan+select even when upstream exceeds 8s")

	var cat struct {
		Sources []struct {
			ID             string `json:"id"`
			NeedsKindsLoad bool   `json:"needsKindsLoad"`
		} `json:"sources"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&cat))
	found := false
	for _, s := range cat.Sources {
		if s.ID == "src_hang_dyn" {
			found = true
			require.True(t, s.NeedsKindsLoad)
		}
	}
	require.True(t, found)
}

func TestLegadoSourcesSummaryGetPatchTrustedAndSubCleanupAPI(t *testing.T) {
	var baseSrvURL string
	feedVersion := 1
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/feed.json" {
			if feedVersion == 1 {
				_, _ = fmt.Fprintf(w, `[
					{"bookSourceName":"Alpha","bookSourceUrl":"%s/a","bookSourceGroup":"小说","bookSourceType":0,"enabled":true,"searchUrl":"/s?q={{key}}","ruleSearch":{"bookList":".b","name":"a@text","bookUrl":"a@href"}},
					{"bookSourceName":"Beta Old","bookSourceUrl":"%s/b","bookSourceType":0,"enabled":true},
					{"bookSourceName":"Beta Final","bookSourceUrl":"%s/b","bookSourceGroup":"奇幻","bookSourceType":0,"enabled":true,"loginUi":"[{\"name\":\"k\",\"type\":\"text\"}]"},
					{"bookSourceName":"Gamma Remove","bookSourceUrl":"%s/g","bookSourceType":0,"enabled":true}
				]`, baseSrvURL, baseSrvURL, baseSrvURL, baseSrvURL)
			} else {
				_, _ = fmt.Fprintf(w, `[
					{"bookSourceName":"Alpha","bookSourceUrl":"%s/a","bookSourceGroup":"小说","bookSourceType":0,"enabled":true,"searchUrl":"/s?q={{key}}","ruleSearch":{"bookList":".b","name":"a@text","bookUrl":"a@href"}},
					{"bookSourceName":"Beta Final","bookSourceUrl":"%s/b","bookSourceGroup":"奇幻","bookSourceType":0,"enabled":true,"loginUi":"[{\"name\":\"k\",\"type\":\"text\"}]"}
				]`, baseSrvURL, baseSrvURL)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()
	baseSrvURL = upstream.URL
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	apiSrv, _, adminTok, userTok := setupPerfAPIServer(t, []string{u.Host}, 32, 5*time.Second)

	// Non-admin must get 403 on summary & single GET.
	rUser := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/sources/summary", http.MethodGet, userTok, nil)
	require.Equal(t, http.StatusForbidden, rUser.StatusCode)
	_ = rUser.Body.Close()

	// Create trusted RuleSub with defaultEnabled=false and refresh.
	rSub := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/rule-subs", http.MethodPost, adminTok, map[string]any{
		"name":           "HTTP Feed",
		"url":            upstream.URL + "/feed.json",
		"isTrusted":      true,
		"defaultEnabled": false,
	})
	require.Equal(t, http.StatusCreated, rSub.StatusCode)
	var subResp struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.NewDecoder(rSub.Body).Decode(&subResp))
	_ = rSub.Body.Close()

	rRef := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/rule-subs/"+subResp.ID+"/refresh", http.MethodPost, adminTok, nil)
	require.Equal(t, http.StatusOK, rRef.StatusCode)
	var refStats struct {
		Imported   int `json:"imported"`
		Duplicates int `json:"duplicates"`
	}
	require.NoError(t, json.NewDecoder(rRef.Body).Decode(&refStats))
	_ = rRef.Body.Close()
	require.Equal(t, 3, refStats.Imported)
	require.Equal(t, 1, refStats.Duplicates)

	// Paginated summary returns light DTO without raw ruleSearch/loginUi/cookies blobs.
	rSum1 := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/sources/summary?limit=2&offset=0&subId="+url.QueryEscape(subResp.ID), http.MethodGet, adminTok, nil)
	require.Equal(t, http.StatusOK, rSum1.StatusCode)
	sumBytes, err := io.ReadAll(rSum1.Body)
	_ = rSum1.Body.Close()
	require.NoError(t, err)
	require.NotContains(t, string(sumBytes), "ruleSearch")
	require.NotContains(t, string(sumBytes), "rawJson")
	var sumPage struct {
		Items  []legado.SourceSummary `json:"items"`
		Total  int                    `json:"total"`
		Limit  int                    `json:"limit"`
		Offset int                    `json:"offset"`
	}
	require.NoError(t, json.Unmarshal(sumBytes, &sumPage))
	require.Equal(t, 3, sumPage.Total)
	require.Len(t, sumPage.Items, 2)

	// Query filter matches Beta Final (hasLoginUi=true), GET single returns full JSON.
	rSumQ := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/sources/summary?q=Beta", http.MethodGet, adminTok, nil)
	require.Equal(t, http.StatusOK, rSumQ.StatusCode)
	var sumQ struct {
		Items []legado.SourceSummary `json:"items"`
		Total int                    `json:"total"`
	}
	require.NoError(t, json.NewDecoder(rSumQ.Body).Decode(&sumQ))
	_ = rSumQ.Body.Close()
	require.Equal(t, 1, sumQ.Total)
	require.Equal(t, "Beta Final", sumQ.Items[0].BookSourceName)
	require.True(t, sumQ.Items[0].HasLoginUI)

	alphaID := legado.SourceIDFromURL(baseSrvURL + "/a")
	rOne := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/sources/"+alphaID, http.MethodGet, adminTok, nil)
	require.Equal(t, http.StatusOK, rOne.StatusCode)
	var fullAlpha legado.BookSource
	require.NoError(t, json.NewDecoder(rOne.Body).Decode(&fullAlpha))
	_ = rOne.Body.Close()
	require.NotNil(t, fullAlpha.RuleSearch)
	require.True(t, fullAlpha.IsTrusted)

	// PATCH Alpha enabled=true + custom name MUST preserve isTrusted=true and ruleSearch!
	rPatch := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/sources/"+alphaID, http.MethodPatch, adminTok, map[string]any{
		"enabled":        true,
		"bookSourceName": "Alpha Edited",
	})
	require.Equal(t, http.StatusOK, rPatch.StatusCode)
	var patchedAlpha legado.BookSource
	require.NoError(t, json.NewDecoder(rPatch.Body).Decode(&patchedAlpha))
	_ = rPatch.Body.Close()
	require.True(t, patchedAlpha.Enabled)
	require.True(t, patchedAlpha.IsTrusted)
	require.Equal(t, subResp.ID, patchedAlpha.SubID)
	require.Equal(t, "Alpha Edited", patchedAlpha.BookSourceName)
	require.NotNil(t, patchedAlpha.RuleSearch)

	// Refresh v2 with ?pruneRemoved=true prunes Gamma while leaving enabled Alpha intact.
	feedVersion = 2
	rRef2 := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/rule-subs/"+subResp.ID+"/refresh?pruneRemoved=true", http.MethodPost, adminTok, nil)
	require.Equal(t, http.StatusOK, rRef2.StatusCode)
	var refStats2 struct {
		Pruned int `json:"pruned"`
	}
	require.NoError(t, json.NewDecoder(rRef2.Body).Decode(&refStats2))
	_ = rRef2.Body.Close()
	require.Equal(t, 1, refStats2.Pruned)

	// Delete sub with ?cleanupSources=true removes remaining disabled Beta, keeps manually enabled Alpha (detached).
	rDel := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/rule-subs/"+subResp.ID+"?cleanupSources=true", http.MethodDelete, adminTok, nil)
	require.Equal(t, http.StatusNoContent, rDel.StatusCode)
	_ = rDel.Body.Close()

	rAfter := doBearerJSON(t, apiSrv.URL+"/api/v1/legado/sources/summary", http.MethodGet, adminTok, nil)
	require.Equal(t, http.StatusOK, rAfter.StatusCode)
	var sumAfter struct {
		Items []legado.SourceSummary `json:"items"`
		Total int                    `json:"total"`
	}
	require.NoError(t, json.NewDecoder(rAfter.Body).Decode(&sumAfter))
	_ = rAfter.Body.Close()
	require.Equal(t, 1, sumAfter.Total)
	require.Equal(t, alphaID, sumAfter.Items[0].SourceID)
	require.Equal(t, "", sumAfter.Items[0].SubID)
}
