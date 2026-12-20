package httpapi_test

import (
	"bufio"
	"context"
	"database/sql"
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

func TestMigration00020And00021CleanupUnsupportedSources(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "mig20_21.db")

	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	defer rawDB.Close()

	prov, err := store.NewMigrationProvider(rawDB)
	require.NoError(t, err)
	_, err = prov.UpTo(ctx, 19)
	require.NoError(t, err)

	insertRow := func(id, srcURL, name string, srcType int, rawJSON string) {
		_, err := rawDB.ExecContext(ctx, `
INSERT INTO legado_sources (
  source_id, book_source_url, book_source_name, book_source_group, book_source_type,
  custom_order, enabled, enabled_explore, is_trusted, sub_id, origin_sub_id, has_login_ui, raw_json, respond_time, last_update_time, updated_at
) VALUES (?, ?, ?, '', ?, 0, 1, 1, 0, '', '', 0, ?, 1000, 0, 0)`,
			id, srcURL, name, srcType, rawJSON)
		require.NoError(t, err)
	}

	insertRow("src_good", "https://good.example.com", "Good Text", 0,
		`{"bookSourceUrl":"https://good.example.com","bookSourceName":"Good Text","bookSourceType":0,"loginUrl":"https://good.example.com/login","weight":42}`)
	insertRow("src_file", "https://file.example.com", "Good File", 3,
		`{"bookSourceUrl":"https://file.example.com","bookSourceName":"Good File","bookSourceType":3,"weight":7}`)
	insertRow("src_audio", "https://audio.example.com", "Audio Source", 1,
		`{"bookSourceUrl":"https://audio.example.com","bookSourceName":"Audio Source","bookSourceType":1}`)
	insertRow("src_webview", "https://wv.example.com", "WebView Source", 0,
		`{"bookSourceUrl":"https://wv.example.com","bookSourceName":"WebView Source","bookSourceType":0,"searchUrl":"https://wv.example.com/s,{\"webView\":true}"}`)
	insertRow("src_webjs", "https://webjs.example.com", "WebJS Source", 0,
		`{"bookSourceUrl":"https://webjs.example.com","bookSourceName":"WebJS Source","bookSourceType":0,"ruleContent":{"content":"p","webJs":"document.body.innerHTML"}}`)

	_, err = prov.Up(ctx)
	require.NoError(t, err)

	var remaining []string
	rows, err := rawDB.QueryContext(ctx, `SELECT source_id FROM legado_sources ORDER BY source_id`)
	require.NoError(t, err)
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		remaining = append(remaining, id)
	}
	require.NoError(t, rows.Close())
	require.Equal(t, []string{"src_file", "src_good"}, remaining)

	var hasLoginURL, weight int
	require.NoError(t, rawDB.QueryRowContext(ctx, `SELECT has_login_url, weight FROM legado_sources WHERE source_id = 'src_good'`).Scan(&hasLoginURL, &weight))
	require.Equal(t, 1, hasLoginURL)
	require.Equal(t, 42, weight)
}

func TestLegadoParitySourcesGroupsBatchPreviewCommit(t *testing.T) {
	e := newEnv(t)

	feed := `[
		{"bookSourceName":"Alpha","bookSourceUrl":"https://alpha.example.com","bookSourceGroup":"精选, 玄幻","bookSourceType":0,"enabled":true,"enabledExplore":true,"weight":10,"respondTime":200,"lastUpdateTime":1000,"loginUrl":"https://alpha.example.com/login"},
		{"bookSourceName":"Beta","bookSourceUrl":"https://beta.example.com","bookSourceGroup":"都市;精选","bookSourceType":3,"enabled":false,"enabledExplore":false,"weight":50,"respondTime":50,"lastUpdateTime":2000},
		{"bookSourceName":"Gamma","bookSourceUrl":"https://gamma.example.com","bookSourceGroup":"","bookSourceType":0,"enabled":true,"enabledExplore":false,"weight":30,"respondTime":100,"lastUpdateTime":3000},
		{"bookSourceName":"AudioOK","bookSourceUrl":"https://audio-ok.example.com","bookSourceGroup":"有声","bookSourceType":1,"enabled":true,"enabledExplore":false,"weight":20,"respondTime":150,"lastUpdateTime":2500},
		{"bookSourceName":"ImageSkip","bookSourceUrl":"https://image.example.com","bookSourceType":2},
		{"bookSourceName":"AudioRegexSkip","bookSourceUrl":"https://audio-regex.example.com","bookSourceType":1,"ruleContent":{"content":"p","sourceRegex":".*\\.mp3"}},
		{"bookSourceName":"AudioWebViewSkip","bookSourceUrl":"https://audio-wv.example.com","bookSourceType":1,"searchUrl":"https://audio-wv.example.com/q,{\"webView\":true}"},
		{"bookSourceName":"BrowserSkip","bookSourceUrl":"https://wv.example.com","bookSourceType":0,"searchUrl":"https://wv.example.com/q,{\"webView\":true}"}
	]`

	// 1. Preview via text payload (accepts non-WebView type=1 audio; skips type=2 image & browser-dependent sources).
	var preview struct {
		Items []struct {
			Index  int               `json:"index"`
			Status string            `json:"status"`
			Source legado.BookSource `json:"source"`
		} `json:"items"`
		Skipped []struct {
			Index  int    `json:"index"`
			Name   string `json:"name"`
			Reason string `json:"reason"`
		} `json:"skipped"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/sources/import/preview", e.admin, map[string]any{
		"text": feed,
	}), http.StatusOK, &preview)
	require.Len(t, preview.Items, 4)
	for _, it := range preview.Items {
		require.Equal(t, "new", it.Status)
	}
	require.Equal(t, legado.SourceTypeAudio, preview.Items[3].Source.BookSourceType)
	require.Len(t, preview.Skipped, 4)
	require.Equal(t, "unsupportedType", preview.Skipped[0].Reason)
	require.Equal(t, "ImageSkip", preview.Skipped[0].Name)
	require.Equal(t, "requiresBrowser", preview.Skipped[1].Reason)
	require.Equal(t, "AudioRegexSkip", preview.Skipped[1].Name)
	require.Equal(t, "requiresBrowser", preview.Skipped[2].Reason)
	require.Equal(t, "AudioWebViewSkip", preview.Skipped[2].Name)
	require.Equal(t, "requiresBrowser", preview.Skipped[3].Reason)
	require.Equal(t, "BrowserSkip", preview.Skipped[3].Name)

	// 2. Commit all 4 previewed sources with customGroup appended.
	toCommit := make([]legado.BookSource, 0, len(preview.Items))
	for _, it := range preview.Items {
		it.Source.IsTrusted = true // must be stripped by manual import invariant
		toCommit = append(toCommit, it.Source)
	}
	var commitResp struct {
		Imported int                 `json:"imported"`
		Failed   int                 `json:"failed"`
		Items    []legado.BookSource `json:"items"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/sources/import/commit", e.admin, map[string]any{
		"sources":     toCommit,
		"customGroup": "导入组",
		"appendGroup": true,
	}), http.StatusCreated, &commitResp)
	require.Equal(t, 4, commitResp.Imported)
	require.Equal(t, 0, commitResp.Failed)
	for _, s := range commitResp.Items {
		require.False(t, s.IsTrusted, "manual import must never be trusted")
	}

	alphaID := legado.SourceIDFromURL("https://alpha.example.com")
	betaID := legado.SourceIDFromURL("https://beta.example.com")
	gammaID := legado.SourceIDFromURL("https://gamma.example.com")
	audioID := legado.SourceIDFromURL("https://audio-ok.example.com")

	// 3. Re-commit modified Alpha with keepName/keepGroup/keepEnabled=true.
	modifiedAlpha := toCommit[0]
	modifiedAlpha.BookSourceName = "Alpha Renamed"
	modifiedAlpha.BookSourceGroup = "新分组"
	modifiedAlpha.Enabled = false
	modifiedAlpha.LastUpdateTime = 9999
	var reCommit struct {
		Items []legado.BookSource `json:"items"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/sources/import/commit", e.admin, map[string]any{
		"sources":     []legado.BookSource{modifiedAlpha},
		"keepName":    true,
		"keepGroup":   true,
		"keepEnabled": true,
	}), http.StatusCreated, &reCommit)
	require.Len(t, reCommit.Items, 1)
	require.Equal(t, "Alpha", reCommit.Items[0].BookSourceName)
	require.Equal(t, "精选,玄幻,导入组", reCommit.Items[0].BookSourceGroup)
	require.True(t, reCommit.Items[0].Enabled)

	// 4. Summary sort/filter/group/sourceType queries.
	type summaryResp struct {
		Total int                    `json:"total"`
		Items []legado.SourceSummary `json:"items"`
	}
	var byGroup summaryResp
	e.expect(e.call(http.MethodGet, "/api/v1/legado/sources/summary?group="+url.QueryEscape("精选"), e.admin, nil), http.StatusOK, &byGroup)
	require.Equal(t, 2, byGroup.Total)

	var byAudio summaryResp
	e.expect(e.call(http.MethodGet, "/api/v1/legado/sources/summary?sourceType=1", e.admin, nil), http.StatusOK, &byAudio)
	require.Equal(t, 1, byAudio.Total)
	require.Equal(t, audioID, byAudio.Items[0].SourceID)

	var needLogin summaryResp
	e.expect(e.call(http.MethodGet, "/api/v1/legado/sources/summary?filter=needLogin", e.admin, nil), http.StatusOK, &needLogin)
	require.Equal(t, 1, needLogin.Total)
	require.Equal(t, alphaID, needLogin.Items[0].SourceID)

	var smartSort summaryResp
	e.expect(e.call(http.MethodGet, "/api/v1/legado/sources/summary?sort=smart", e.admin, nil), http.StatusOK, &smartSort)
	require.Equal(t, []string{betaID, gammaID, audioID, alphaID}, []string{smartSort.Items[0].SourceID, smartSort.Items[1].SourceID, smartSort.Items[2].SourceID, smartSort.Items[3].SourceID})

	var respondDesc summaryResp
	e.expect(e.call(http.MethodGet, "/api/v1/legado/sources/summary?sort=respondTime&order=desc", e.admin, nil), http.StatusOK, &respondDesc)
	require.Equal(t, alphaID, respondDesc.Items[0].SourceID)

	// 5. Group list, rename, remove.
	var grpList struct {
		Items []legado.GroupCount `json:"items"`
	}
	e.expect(e.call(http.MethodGet, "/api/v1/legado/sources/groups", e.admin, nil), http.StatusOK, &grpList)
	require.NotEmpty(t, grpList.Items)

	var aff struct {
		Affected int `json:"affected"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/sources/groups/rename", e.admin, map[string]any{
		"from": "精选", "to": "优选",
	}), http.StatusOK, &aff)
	require.Equal(t, 2, aff.Affected)

	e.expect(e.call(http.MethodPost, "/api/v1/legado/sources/groups/remove", e.admin, map[string]any{
		"name": "导入组",
	}), http.StatusOK, &aff)
	require.Equal(t, 4, aff.Affected)

	var noGrp summaryResp
	e.expect(e.call(http.MethodGet, "/api/v1/legado/sources/summary?filter=noGroup", e.admin, nil), http.StatusOK, &noGrp)
	require.Equal(t, 1, noGrp.Total)
	require.Equal(t, gammaID, noGrp.Items[0].SourceID)

	// 6. Batch actions & exportSelected.
	e.expect(e.call(http.MethodPost, "/api/v1/legado/sources/batch", e.admin, map[string]any{
		"ids": []string{gammaID}, "action": "toTop",
	}), http.StatusOK, &aff)
	require.Equal(t, 1, aff.Affected)

	var exported []legado.BookSource
	e.expect(e.call(http.MethodPost, "/api/v1/legado/sources/export", e.admin, map[string]any{
		"ids": []string{gammaID, alphaID},
	}), http.StatusOK, &exported)
	require.Len(t, exported, 2)
	require.Equal(t, gammaID, exported[0].SourceID)
	require.Equal(t, alphaID, exported[1].SourceID)

	// 7. ReplaceRule preview/commit/groups/batch/exportSelected.
	var rrPrev struct {
		Items []struct {
			Status string             `json:"status"`
			Rule   legado.ReplaceRule `json:"rule"`
		} `json:"items"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/replace-rules/import/preview", e.admin, map[string]any{
		"text": `[{"name":"CleanAd","group":"广告","pattern":"AD123","replacement":"","scopeContent":true,"isEnabled":true}]`,
	}), http.StatusOK, &rrPrev)
	require.Len(t, rrPrev.Items, 1)
	require.Equal(t, "new", rrPrev.Items[0].Status)

	var rrCommit struct {
		Imported int                  `json:"imported"`
		Items    []legado.ReplaceRule `json:"items"`
	}
	e.expect(e.call(http.MethodPost, "/api/v1/legado/replace-rules/import/commit", e.admin, map[string]any{
		"rules": []legado.ReplaceRule{rrPrev.Items[0].Rule},
	}), http.StatusCreated, &rrCommit)
	require.Equal(t, 1, rrCommit.Imported)
	rrID := rrCommit.Items[0].ID

	e.expect(e.call(http.MethodPost, "/api/v1/legado/replace-rules/batch", e.admin, map[string]any{
		"ids": []string{rrID}, "action": "disable",
	}), http.StatusOK, &aff)
	require.Equal(t, 1, aff.Affected)

	var rrExport []legado.ReplaceRule
	e.expect(e.call(http.MethodPost, "/api/v1/legado/replace-rules/export", e.admin, map[string]any{
		"ids": []string{rrID},
	}), http.StatusOK, &rrExport)
	require.Len(t, rrExport, 1)
	require.False(t, rrExport[0].IsEnabled)

	e.expect(e.call(http.MethodPost, "/api/v1/legado/replace-rules/groups/rename", e.admin, map[string]any{
		"from": "广告", "to": "净化",
	}), http.StatusOK, &aff)
	require.Equal(t, 1, aff.Affected)

	e.expect(e.call(http.MethodPost, "/api/v1/legado/replace-rules/groups/remove", e.admin, map[string]any{
		"name": "净化",
	}), http.StatusOK, &aff)
	require.Equal(t, 1, aff.Affected)
}

func TestLegadoCheckSSEAndDiscoverBookInfoAndGroupScope(t *testing.T) {
	ctx := context.Background()

	var site *httptest.Server
	site = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sub.json":
			w.Header().Set("Content-Type", "application/json")
			goodSrc := legado.BookSource{
				BookSourceURL:     site.URL + "#good",
				BookSourceName:    "GoodSite",
				BookSourceGroup:   "精选,搜索失效", // stale invalid marker must be cleared on pass
				BookSourceComment: "keep this comment intact",
				BookSourceType:    0,
				Enabled:           true,
				EnabledExplore:    false,
				SearchURL:         site.URL + "/search?q={{key}}",
				RuleSearch: &legado.SearchRule{
					BookList: ".item",
					Name:     ".title@text",
					Author:   ".author@text",
					BookURL:  ".title@href",
				},
				RuleBookInfo: &legado.BookInfoRule{
					Name:   "h1@text",
					Author: ".author@text",
					Intro:  ".intro@text",
					TocURL: ".toc@href",
				},
				RuleToc: &legado.TocRule{
					ChapterList: ".chs li a",
					ChapterName: "text",
					ChapterURL:  "href",
				},
				RuleContent: &legado.ContentRule{
					Content: "#content@text",
				},
			}
			badSrc := goodSrc
			badSrc.BookSourceURL = site.URL + "#bad"
			badSrc.BookSourceName = "BadSearchSite"
			badSrc.BookSourceGroup = "精选"
			badSrc.SearchURL = site.URL + "/search?q=empty"
			wvSrc := goodSrc
			wvSrc.BookSourceURL = site.URL + "#wv"
			wvSrc.BookSourceName = "WebViewSkipInSub"
			wvSrc.SearchURL = site.URL + `/search?q={{key}},{"webView":true}`
			_ = json.NewEncoder(w).Encode([]legado.BookSource{goodSrc, badSrc, wvSrc})
		case "/search":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.URL.Query().Get("q") == "empty" {
				_, _ = io.WriteString(w, `<html><body></body></html>`)
				return
			}
			_, _ = io.WriteString(w, `<html><body><div class="item"><a class="title" href="/book/1">我的世界</a><span class="author">张三</span></div></body></html>`)
		case "/book/1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><body><h1>我的世界</h1><p class="author">张三</p><p class="intro">简介正文</p><a class="toc" href="/toc/1">目录</a></body></html>`)
		case "/toc/1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><body><ul class="chs"><li><a href="/ch/1">第一章</a></li></ul></body></html>`)
		case "/ch/1":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><body><div id="content">这是第一章的正文内容。</div></body></html>`)
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, `<html><body>ok</body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()

	su, err := url.Parse(site.URL)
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
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Version: "legado-parity-test",
	})
	require.NoError(t, err)
	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	// Login.
	loginResp, err := http.Post(apiSrv.URL+"/api/v1/auth/login", "application/json",
		strings.NewReader(`{"username":"admin","password":"secretpass123"}`))
	require.NoError(t, err)
	var tokResp struct {
		AccessToken string `json:"accessToken"`
	}
	require.NoError(t, json.NewDecoder(loginResp.Body).Decode(&tokResp))
	_ = loginResp.Body.Close()
	token := tokResp.AccessToken

	// Sync trusted RuleSub: verifies WebView source is filtered out during subscription sync too!
	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:      "Parity Sub",
		URL:       site.URL + "/sub.json",
		IsTrusted: true,
	})
	require.NoError(t, err)
	refRes, err := repo.RefreshRuleSub(ctx, sub.ID, sup.FetchRuleSub)
	require.NoError(t, err)
	require.Equal(t, 2, refRes.Imported)
	require.Equal(t, 1, refRes.Failed, "WebView source must be rejected during subscription sync")

	goodID := legado.SourceIDFromURL(site.URL + "#good")
	badID := legado.SourceIDFromURL(site.URL + "#bad")

	// 1. CheckLegadoSourcesSSE over both sources.
	reqBody := fmt.Sprintf(`{"ids":[%q,%q],"keyword":"我的","timeoutSeconds":30,"checkDomain":true,"checkSearch":true,"checkDiscovery":false,"checkInfo":true,"checkCategory":true,"checkContent":true}`, goodID, badID)
	req, err := http.NewRequest(http.MethodPost, apiSrv.URL+"/api/v1/legado/sources/check", strings.NewReader(reqBody))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	results := map[string]struct {
		Ok            bool     `json:"ok"`
		InvalidGroups []string `json:"invalidGroups"`
		Group         string   `json:"group"`
	}{}
	var doneEvt struct {
		Total  int `json:"total"`
		Passed int `json:"passed"`
		Failed int `json:"failed"`
	}
	sc := bufio.NewScanner(resp.Body)
	var curEvent string
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ") {
			curEvent = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			payload := strings.TrimPrefix(line, "data: ")
			switch curEvent {
			case "result":
				var r struct {
					SourceID      string   `json:"sourceId"`
					Ok            bool     `json:"ok"`
					InvalidGroups []string `json:"invalidGroups"`
					Group         string   `json:"group"`
				}
				require.NoError(t, json.Unmarshal([]byte(payload), &r))
				results[r.SourceID] = struct {
					Ok            bool     `json:"ok"`
					InvalidGroups []string `json:"invalidGroups"`
					Group         string   `json:"group"`
				}{Ok: r.Ok, InvalidGroups: r.InvalidGroups, Group: r.Group}
			case "done":
				require.NoError(t, json.Unmarshal([]byte(payload), &doneEvt))
			}
		}
	}
	require.NoError(t, sc.Err())
	require.Equal(t, 2, doneEvt.Total)
	require.Equal(t, 1, doneEvt.Passed)
	require.Equal(t, 1, doneEvt.Failed)
	require.True(t, results[goodID].Ok)
	require.Equal(t, "精选", results[goodID].Group)
	require.False(t, results[badID].Ok)
	require.Contains(t, results[badID].InvalidGroups, "搜索失效")

	// Verify bookSourceComment was NOT modified by check.
	storedGood, err := repo.GetSource(ctx, goodID)
	require.NoError(t, err)
	require.NotNil(t, storedGood)
	require.Equal(t, "keep this comment intact", storedGood.BookSourceComment)

	// 2. GetDiscoverBookInfo returns book metadata and library membership.
	infoReq, err := http.NewRequest(http.MethodGet, apiSrv.URL+"/api/v1/discover/book?source="+url.QueryEscape(goodID)+"&url="+url.QueryEscape(site.URL+"/book/1"), nil)
	require.NoError(t, err)
	infoReq.Header.Set("Authorization", "Bearer "+token)
	infoResp, err := http.DefaultClient.Do(infoReq)
	require.NoError(t, err)
	defer infoResp.Body.Close()
	require.Equal(t, http.StatusOK, infoResp.StatusCode)
	var bookInfo struct {
		SourceID   string `json:"sourceId"`
		SourceName string `json:"sourceName"`
		Name       string `json:"name"`
		Author     string `json:"author"`
		Intro      string `json:"intro"`
		InLibrary  bool   `json:"inLibrary"`
	}
	require.NoError(t, json.NewDecoder(infoResp.Body).Decode(&bookInfo))
	require.Equal(t, "我的世界", bookInfo.Name)
	require.Equal(t, "张三", bookInfo.Author)
	require.Equal(t, "简介正文", bookInfo.Intro)
	require.False(t, bookInfo.InLibrary)

	// 3. DiscoverSearchSSE matches group token in multi-group source.
	grp := "精选,奇幻"
	_, err = repo.PatchSource(ctx, goodID, legado.SourcePatch{BookSourceGroup: &grp})
	require.NoError(t, err)
	sReq, err := http.NewRequest(http.MethodGet, apiSrv.URL+"/api/v1/discover/search?q="+url.QueryEscape("我的")+"&scope="+url.QueryEscape("奇幻"), nil)
	require.NoError(t, err)
	sReq.Header.Set("Authorization", "Bearer "+token)
	sResp, err := http.DefaultClient.Do(sReq)
	require.NoError(t, err)
	bodyBytes, err := io.ReadAll(sResp.Body)
	require.NoError(t, sResp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, sResp.StatusCode)
	require.Contains(t, string(bodyBytes), "我的世界")
}
