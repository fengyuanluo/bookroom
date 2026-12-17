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
	"os"
	"path/filepath"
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

func TestPhase0HelperWorker(t *testing.T) {
	if os.Getenv("BOOKROOM_HTTPAPI_TEST_WORKER") != "1" {
		return
	}
	hosts, mem, maxConc := legadoworker.ParseWorkerEnv()
	_ = legadoworker.RunWorker(context.Background(), hosts, mem, maxConc)
	os.Exit(0)
}

// TestPhase0EndToEndVerticalSlice proves the full BookRoom-Search -> BookRoom-Server slice:
//   - Login issues Bearer JWT + Path=/api HttpOnly SameSite=Lax bookroom_access cookie
//   - Go API strictly rejects Cookie-only requests (401 -> zero CSRF)
//   - Retired /api/opds/proxy returns 410 Gone
//   - RuleSub refreshes standard Legado /sources.json?token= from whitelisted internal Search host
//   - /api/v1/discover/catalog returns pinned built-in "library" + UAA source with ExploreKind[]
//   - /api/v1/discover/search streams SSE 4-bucket merged results
//   - /api/v1/discover/cover proxies UAA cover with Cross-Origin-Resource-Policy: same-origin
//   - /api/v1/discover/import creates EPUB3 serial & /api/v1/works/:id/check-update appends new chapter
func TestPhase0EndToEndVerticalSlice(t *testing.T) {
	ctx := context.Background()
	pngBytes := []byte("\x89PNG\r\n\x1a\nuaa-cover-png")
	const consumerTok = "brs_test_scoped_consumer_token"
	var chCount atomic.Int32
	chCount.Store(2)

	// Simulated BookRoom-Search (exact v2 standard Legado /sources.json?token= + /c/uaa/* contract).
	var searchSrv *httptest.Server
	searchSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sources.json":
			if r.URL.Query().Get("token") != consumerTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			hdr, _ := json.Marshal(map[string]string{"Authorization": "Bearer " + consumerTok})
			kinds, _ := json.Marshal([]legado.ExploreKind{
				{Title: "热门排行", URL: searchSrv.URL + "/c/uaa/explore?kind=hot&page={{page}}", Type: "url"},
			})
			_ = json.NewEncoder(w).Encode([]legado.BookSource{{
				BookSourceURL:   searchSrv.URL + "/c/uaa",
				BookSourceName:  "BookRoom-Search · UAA小说",
				BookSourceGroup: "BookRoom-Search",
				BookSourceType:  0,
				Enabled:         true,
				EnabledExplore:  true,
				Header:          string(hdr),
				SearchURL:       searchSrv.URL + "/c/uaa/search?key={{key}}&page={{page}}",
				ExploreURL:      string(kinds),
				RuleSearch:      &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", CoverURL: "$.coverUrl", BookURL: "$.bookUrl"},
				RuleExplore:     &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", CoverURL: "$.coverUrl", BookURL: "$.bookUrl"},
				RuleBookInfo:    &legado.BookInfoRule{Name: "$.name", Author: "$.author", Intro: "$.intro", CoverURL: "$.coverUrl", TocURL: "$.tocUrl"},
				RuleToc:         &legado.TocRule{ChapterList: "$.chapters[*]", ChapterName: "$.title", ChapterURL: "$.url"},
				RuleContent:     &legado.ContentRule{Content: "$.content"},
			}})
		case "/c/uaa/search":
			if r.Header.Get("Authorization") != "Bearer "+consumerTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"items":[{"id":"42","name":"深空彼岸","author":"辰东","coverUrl":"%s/c/uaa/cover?id=42","bookUrl":"%s/c/uaa/book?id=42"}]}`, searchSrv.URL, searchSrv.URL)
		case "/c/uaa/book":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":"42","name":"深空彼岸","author":"辰东","intro":"宇宙史诗","coverUrl":"%s/c/uaa/cover?id=42","tocUrl":"%s/c/uaa/toc?id=42"}`, searchSrv.URL, searchSrv.URL)
		case "/c/uaa/toc":
			w.Header().Set("Content-Type", "application/json")
			n := int(chCount.Load())
			chs := make([]map[string]any, 0, n)
			for i := 1; i <= n; i++ {
				chs = append(chs, map[string]any{
					"index": i - 1,
					"id":    fmt.Sprintf("c%d", i),
					"title": fmt.Sprintf("第%d章", i),
					"url":   fmt.Sprintf("%s/c/uaa/chapter?id=c%d", searchSrv.URL, i),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"chapters": chs})
		case "/c/uaa/chapter":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"content":"章节 %s 正文段落。"}`, r.URL.Query().Get("id"))
		case "/c/uaa/cover":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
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

	cfg := &config.Config{
		DataDir:            dataDir,
		MaxUpload:          64 << 20,
		TrustedSourceHosts: trusted,
	}
	srv, err := httpapi.New(httpapi.Deps{
		Cfg: cfg, Store: st, Auth: authSvc, Lib: lib,
		Sync: readest.NewSync(st), Storage: storage,
		Replicas: readest.NewReplicas(st), Vocabulary: readest.NewVocabulary(st),
		Kosync: kosync.New(st), OPDS: &opds.Catalog{Lib: lib},
		Stats: stats.New(st), Legado: legado.NewRepo(st, trusted),
		Worker: sup, Serial: serial.New(st, dataDir),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "phase0-test",
	})
	require.NoError(t, err)
	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	// 1. Login -> gets Bearer JWT + Path=/api HttpOnly SameSite=Lax bookroom_access cookie.
	resp, err := http.Post(apiSrv.URL+"/api/v1/auth/login", "application/json",
		bytes.NewBufferString(`{"username":"admin","password":"secretpass123"}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var accessCookie *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == "bookroom_access" {
			accessCookie = ck
		}
	}
	require.NotNil(t, accessCookie, "login must emit bookroom_access HttpOnly cookie")
	require.Equal(t, "/api", accessCookie.Path)
	require.True(t, accessCookie.HttpOnly)
	require.Equal(t, http.SameSiteLaxMode, accessCookie.SameSite)
	var tokResp struct {
		AccessToken string `json:"accessToken"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&tokResp))
	_ = resp.Body.Close()
	require.NotEmpty(t, tokResp.AccessToken)

	// 2. Hard CSRF Invariant: Go API MUST REJECT requests carrying ONLY Cookie (no Bearer).
	for _, path := range []string{"/api/v1/me", "/api/v1/discover/catalog"} {
		req, _ := http.NewRequest(http.MethodGet, apiSrv.URL+path, nil)
		req.AddCookie(accessCookie)
		r, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusUnauthorized, r.StatusCode, "Go API must reject cookie-only auth on %s", path)
		_ = r.Body.Close()
	}

	doAuth := func(method, path string, body string) *http.Response {
		var rd io.Reader
		if body != "" {
			rd = bytes.NewBufferString(body)
		}
		req, err := http.NewRequest(method, apiSrv.URL+path, rd)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		r, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		return r
	}

	// 3. Retired proxy endpoint returns 410 Gone.
	rGone := doAuth(http.MethodGet, "/api/opds/proxy?url=https://example.com", "")
	require.Equal(t, http.StatusGone, rGone.StatusCode)
	_ = rGone.Body.Close()

	// 4. Create & refresh RuleSub pointing at whitelisted BookRoom-Search /sources.json?token=.
	subPayload := fmt.Sprintf(`{"name":"BookRoom-Search","url":"%s/sources.json?token=%s","type":0,"isTrusted":true}`, searchSrv.URL, consumerTok) // F-24: trust must be explicit, never inferred from host
	rSub := doAuth(http.MethodPost, "/api/v1/legado/rule-subs", subPayload)
	require.Equal(t, http.StatusCreated, rSub.StatusCode)
	var subObj struct {
		ID        string `json:"id"`
		IsTrusted bool   `json:"isTrusted"`
	}
	require.NoError(t, json.NewDecoder(rSub.Body).Decode(&subObj))
	_ = rSub.Body.Close()
	require.True(t, subObj.IsTrusted)

	rRef := doAuth(http.MethodPost, "/api/v1/legado/rule-subs/"+subObj.ID+"/refresh", "")
	require.Equal(t, http.StatusOK, rRef.StatusCode)
	_ = rRef.Body.Close()

	// 5. /api/v1/discover/catalog returns pinned "library" first + UAA source with ExploreKind[].
	rCat := doAuth(http.MethodGet, "/api/v1/discover/catalog", "")
	require.Equal(t, http.StatusOK, rCat.StatusCode)
	var cat struct {
		Sources []struct {
			ID      string               `json:"id"`
			Builtin bool                 `json:"builtin"`
			Kinds   []legado.ExploreKind `json:"kinds"`
		} `json:"sources"`
	}
	require.NoError(t, json.NewDecoder(rCat.Body).Decode(&cat))
	_ = rCat.Body.Close()
	require.Len(t, cat.Sources, 2)
	require.Equal(t, "library", cat.Sources[0].ID)
	require.True(t, cat.Sources[0].Builtin)
	uaaSourceID := cat.Sources[1].ID
	require.Len(t, cat.Sources[1].Kinds, 1)

	// 6. SSE /api/v1/discover/search streams merged 4-bucket results containing UAA hit.
	rSSE := doAuth(http.MethodGet, "/api/v1/discover/search?q="+url.QueryEscape("深空彼岸"), "")
	require.Equal(t, http.StatusOK, rSSE.StatusCode)
	require.Contains(t, rSSE.Header.Get("Content-Type"), "text/event-stream")
	sseBytes, _ := io.ReadAll(rSSE.Body)
	_ = rSSE.Body.Close()
	require.Contains(t, string(sseBytes), "深空彼岸")
	require.Contains(t, string(sseBytes), "event: done")

	// 7. /api/v1/discover/cover proxies UAA cover with Cross-Origin-Resource-Policy: same-origin.
	covPath := fmt.Sprintf("/api/v1/discover/cover?source=%s&url=%s",
		url.QueryEscape(uaaSourceID), url.QueryEscape(searchSrv.URL+"/c/uaa/cover?id=42"))
	rCov := doAuth(http.MethodGet, covPath, "")
	require.Equal(t, http.StatusOK, rCov.StatusCode)
	require.Equal(t, "same-origin", rCov.Header.Get("Cross-Origin-Resource-Policy"))
	gotCov, _ := io.ReadAll(rCov.Body)
	_ = rCov.Body.Close()
	require.Equal(t, pngBytes, gotCov)

	// 8. Import EPUB3 serial -> 2 chapters, then upstream adds chapter 3 -> check-update -> 3 chapters, stable metaHash!
	impPayload := fmt.Sprintf(`{"sourceId":"%s","bookUrl":"%s/c/uaa/book?id=42","format":"epub","shelf":"玄幻"}`, uaaSourceID, searchSrv.URL)
	rImp := doAuth(http.MethodPost, "/api/v1/discover/import", impPayload)
	require.Equal(t, http.StatusCreated, rImp.StatusCode)
	var impRes serial.IngestResult
	require.NoError(t, json.NewDecoder(rImp.Body).Decode(&impRes))
	_ = rImp.Body.Close()
	require.True(t, impRes.IsSerial)
	require.Equal(t, 2, impRes.ChapterCount)

	chCount.Store(3)
	rUpd := doAuth(http.MethodPost, "/api/v1/works/"+impRes.WorkID+"/check-update", "")
	require.Equal(t, http.StatusOK, rUpd.StatusCode)
	var updRes struct {
		Updated      bool   `json:"updated"`
		Hash         string `json:"hash"`
		OldHash      string `json:"oldHash"`
		MetaHash     string `json:"metaHash"`
		ChapterCount int    `json:"chapterCount"`
		AddedCount   int    `json:"addedCount"`
	}
	require.NoError(t, json.NewDecoder(rUpd.Body).Decode(&updRes))
	_ = rUpd.Body.Close()
	require.True(t, updRes.Updated)
	require.Equal(t, impRes.Hash, updRes.OldHash)
	require.NotEqual(t, impRes.Hash, updRes.Hash)
	require.Equal(t, impRes.MetaHash, updRes.MetaHash)
	require.Equal(t, 3, updRes.ChapterCount)
	require.Equal(t, 1, updRes.AddedCount)
}
