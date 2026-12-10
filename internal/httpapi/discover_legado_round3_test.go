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

	// 2. Partial batch import: 2 valid sources + 2 invalid sources (missing URL & unsupported audio type=1).
	batchRaw := `[
		{"bookSourceName":"Valid Text","bookSourceUrl":"https://valid-text.example.com","bookSourceType":0,"enabled":true},
		{"bookSourceName":"Broken Type","bookSourceUrl":"https://audio.example.com","bookSourceType":1,"enabled":true},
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
