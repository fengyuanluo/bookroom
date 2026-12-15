package legado_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/script"
	"bookroom/internal/store"
)

func TestEngineProbeDomainHeadFallbackAndSSRF(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	var rangeHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		if r.Method == http.MethodGet {
			rangeHeader = r.Header.Get("Range")
		}
		mu.Unlock()
		if r.URL.Path == "/head-method" && r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	ctx := context.Background()

	blocked := legado.NewEngine(nil)
	res, err := blocked.ProbeDomain(ctx, &legado.BookSource{BookSourceURL: srv.URL}, srv.URL)
	require.NoError(t, err)
	require.False(t, res.Reachable)
	require.Equal(t, string("ssrf_blocked"), res.ErrorCode)

	eng := newLoopbackTestEngine()
	src := &legado.BookSource{BookSourceURL: srv.URL, BookSourceName: "probe"}
	res, err = eng.ProbeDomain(ctx, src, srv.URL)
	require.NoError(t, err)
	require.True(t, res.Reachable)
	require.Equal(t, http.StatusOK, res.Status)

	mu.Lock()
	methods = nil
	rangeHeader = ""
	mu.Unlock()
	res, err = eng.ProbeDomain(ctx, src, srv.URL+"/head-method")
	require.NoError(t, err)
	require.True(t, res.Reachable)
	require.Equal(t, http.StatusOK, res.Status)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{http.MethodHead, http.MethodGet}, methods)
	require.Equal(t, "bytes=0-0", rangeHeader)
}

func TestEngineRenderTemplateMultiPagePlaceholders(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><ul><li><a href="/book/1">Book</a></li></ul></body></html>`))
	}))
	defer srv.Close()

	eng := newLoopbackTestEngine()
	src := &legado.BookSource{
		SourceID:       "src_pages",
		BookSourceURL:  srv.URL,
		BookSourceName: "Pages",
		BookSourceType: legado.SourceTypeText,
		SearchURL:      srv.URL + "/list/<1,2,3>",
		RuleSearch:     &legado.SearchRule{BookList: "li", Name: "a@text", BookURL: "a@href"},
	}
	for page := 1; page <= 4; page++ {
		hits, err := eng.Search(context.Background(), src, "k", page)
		require.NoError(t, err)
		require.Len(t, hits, 1)
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"/list/1", "/list/2", "/list/3", "/list/3"}, paths)
}

func TestEngineBookInfoCoverStrictAndRuleFatalErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><h1>Title</h1><a class="self" href="/book/1">self</a></body></html>`))
	}))
	defer srv.Close()
	eng := newLoopbackTestEngine()
	ctx := context.Background()
	base := legado.BookSource{
		SourceID:       "src_cover",
		BookSourceURL:  srv.URL,
		BookSourceName: "Cover",
		BookSourceType: legado.SourceTypeText,
	}

	src := base
	src.RuleBookInfo = &legado.BookInfoRule{Name: "h1@text", CoverURL: ".missing@src"}
	info, err := eng.BookInfo(ctx, &src, srv.URL+"/book/1")
	require.NoError(t, err)
	require.Equal(t, "Title", info.Name)
	require.Empty(t, info.CoverURL, "missing cover selector must not fall back to page URL")

	src2 := base
	src2.RuleBookInfo = &legado.BookInfoRule{Name: "h1@text", CoverURL: "a.self@href"}
	info2, err := eng.BookInfo(ctx, &src2, srv.URL+"/book/1")
	require.NoError(t, err)
	require.Empty(t, info2.CoverURL, "cover equal to page URL must be cleared")

	src3 := base
	src3.RuleBookInfo = &legado.BookInfoRule{Name: `@js:while(true){}`}
	tctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	_, err = eng.BookInfo(tctx, &src3, srv.URL+"/book/1")
	require.Error(t, err)
	require.True(t, errors.Is(err, script.ErrScriptTimeout) || errors.Is(err, context.DeadlineExceeded), "unexpected error: %v", err)
}

func TestRepoUpdateSourceCheckResultsBatch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "check-batch.db"))
	require.NoError(t, err)
	defer st.Close()
	repo := legado.NewRepo(st, nil)

	srcA := legado.BookSource{BookSourceURL: "https://a.example.com", BookSourceName: "A", BookSourceType: legado.SourceTypeText, Enabled: true}
	srcB := legado.BookSource{BookSourceURL: "https://b.example.com", BookSourceName: "B", BookSourceType: legado.SourceTypeText, Enabled: true}
	savedA, err := repo.UpsertSource(ctx, srcA, false)
	require.NoError(t, err)
	savedB, err := repo.UpsertSource(ctx, srcB, false)
	require.NoError(t, err)

	require.NoError(t, repo.UpdateSourceCheckResults(ctx, nil))
	err = repo.UpdateSourceCheckResults(ctx, []legado.SourceCheckUpdate{
		{SourceID: savedA.SourceID, Group: "正常", RespondTime: 123},
		{SourceID: savedB.SourceID, Group: "正常,校验超时", RespondTime: 456},
	})
	require.NoError(t, err)

	gotA, err := repo.GetSource(ctx, savedA.SourceID)
	require.NoError(t, err)
	require.Equal(t, "正常", gotA.BookSourceGroup)
	require.Equal(t, int64(123), gotA.RespondTime)
	gotB, err := repo.GetSource(ctx, savedB.SourceID)
	require.NoError(t, err)
	require.Equal(t, "正常,校验超时", gotB.BookSourceGroup)
	require.Equal(t, int64(456), gotB.RespondTime)
}

func TestUpsertRuleSubDuplicateURLConflict(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "sub-dup.db"))
	require.NoError(t, err)
	defer st.Close()
	repo := legado.NewRepo(st, nil)
	sub1, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "One", URL: "https://dup.example.com/sub.json"})
	require.NoError(t, err)

	// Re-upserting without an explicit ID updates the existing sub by URL.
	reupserted, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "One Renamed", URL: "https://dup.example.com/sub.json"})
	require.NoError(t, err)
	require.Equal(t, sub1.ID, reupserted.ID)

	// Explicit different ID reusing an existing URL returns ErrConflict.
	_, err = repo.UpsertRuleSub(ctx, legado.RuleSub{ID: "sub_explicit_conflict", Name: "Two", URL: "https://dup.example.com/sub.json"})
	require.Error(t, err)
	require.ErrorIs(t, err, domain.ErrConflict)

	// Updating an existing sub's URL to collide with another sub returns ErrConflict.
	sub2, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "Two", URL: "https://other.example.com/sub.json"})
	require.NoError(t, err)
	sub2.URL = "https://dup.example.com/sub.json"
	_, err = repo.UpsertRuleSub(ctx, sub2)
	require.Error(t, err)
	require.ErrorIs(t, err, domain.ErrConflict)
}

func TestEngineInfoMapPersistsAcrossSessions(t *testing.T) {
	ctx := context.Background()
	eng := newLoopbackTestEngine()
	src := &legado.BookSource{
		SourceID:       "src_infomap",
		BookSourceURL:  "https://info.example.com",
		BookSourceName: "Info",
		BookSourceType: legado.SourceTypeText,
		LoginUI:        `@js:infoMap.put("token","abc"); infoMap.save(0,true); "[]"`,
	}
	res, err := eng.LoginUI(ctx, src)
	require.NoError(t, err)
	require.Equal(t, "abc", res.InfoMap["token"])
	require.Contains(t, src.Variables, domain.VariableNameExploreInfoMap)
	require.Contains(t, src.Variables[domain.VariableNameExploreInfoMap], `"token":"abc"`)

	// Fresh Engine (empty in-memory InfoMap cache) must hydrate from source variables.
	eng2 := newLoopbackTestEngine()
	res2, err := eng2.LoginUI(ctx, src)
	require.NoError(t, err)
	require.Equal(t, "abc", res2.InfoMap["token"])

	// RunLoginAction persists infoMap inputs immediately into returned state variables.
	action, err := eng.RunLoginAction(ctx, src, map[string]string{"user": "alice"}, `infoMap.put("logged","yes");`)
	require.NoError(t, err)
	require.Contains(t, action.State.Variables[domain.VariableNameExploreInfoMap], `"user":"alice"`)
	require.Contains(t, strings.TrimSpace(action.State.Variables[domain.VariableNameExploreInfoMap]), `"logged":"yes"`)
}
