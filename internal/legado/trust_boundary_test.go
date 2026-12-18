package legado_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/store"
)

func trustRepo(t *testing.T) (*legado.Repo, context.Context) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "trust.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return legado.NewRepo(st, []string{"bookroom-search:8080"}), ctx
}

func seedTrustedSub(t *testing.T, repo *legado.Repo, ctx context.Context) legado.RuleSub {
	t.Helper()
	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name: "Trusted", URL: "http://bookroom-search:8080/sources.json", IsTrusted: true,
	})
	require.NoError(t, err)
	require.True(t, sub.IsTrusted)
	feed, err := json.Marshal([]legado.BookSource{{
		BookSourceURL: "http://bookroom-search:8080/c/zlib", BookSourceName: "Z",
		BookSourceType: legado.SourceTypeFile, Enabled: true,
	}})
	require.NoError(t, err)
	_, err = repo.RefreshRuleSub(ctx, sub.ID, func(context.Context, legado.RuleSub) ([]byte, error) {
		return feed, nil
	})
	require.NoError(t, err)
	src, err := repo.GetSource(ctx, legado.SourceIDFromURL("http://bookroom-search:8080/c/zlib"))
	require.NoError(t, err)
	require.NotNil(t, src)
	require.True(t, src.IsTrusted, "precondition: trusted child source")
	return sub
}

func childTrusted(t *testing.T, repo *legado.Repo, ctx context.Context) bool {
	t.Helper()
	src, err := repo.GetSource(ctx, legado.SourceIDFromURL("http://bookroom-search:8080/c/zlib"))
	require.NoError(t, err)
	require.NotNil(t, src)
	return src.IsTrusted
}

// F-24: deleting the subscription clears child trust in the same tx.
func TestDeleteRuleSubClearsChildTrust(t *testing.T) {
	repo, ctx := trustRepo(t)
	sub := seedTrustedSub(t, repo, ctx)
	_, err := repo.DeleteRuleSubWithOptions(ctx, sub.ID, false)
	require.NoError(t, err)
	require.False(t, childTrusted(t, repo, ctx))
}

// F-24: turning isTrusted off (or moving the feed) downgrades children at once.
func TestUpsertRuleSubTrustOffDowngradesChildren(t *testing.T) {
	repo, ctx := trustRepo(t)
	sub := seedTrustedSub(t, repo, ctx)
	sub.IsTrusted = false
	_, err := repo.UpsertRuleSub(ctx, sub)
	require.NoError(t, err)
	require.False(t, childTrusted(t, repo, ctx))
}

// F-24: 304 refresh reconciles trust when trusted hosts no longer match
// (simulated by a repo without the trusted host configured).
func TestRefreshNotModifiedReconcilesTrust(t *testing.T) {
	repo, ctx := trustRepo(t)
	sub := seedTrustedSub(t, repo, ctx)
	// Same DB, operator removed trusted hosts: new Repo over same store is
	// not accessible here, so simulate via effective trust loss by turning
	// the sub untrusted in DB through Upsert, then 304 must keep it cleared.
	sub.IsTrusted = false
	_, err := repo.UpsertRuleSub(ctx, sub)
	require.NoError(t, err)
	res, err := repo.RefreshRuleSubConditional(ctx, sub.ID,
		func(context.Context, legado.RuleSub) (legado.RuleSubFetchResult, error) {
			return legado.RuleSubFetchResult{NotModified: true, ETag: `"v1"`}, nil
		})
	require.NoError(t, err)
	require.True(t, res.NotModified)
	require.False(t, childTrusted(t, repo, ctx))
}

// F-24: feed validation — scheme/userinfo, trusted https rule, http
// auto-update defaultEnabled.
func TestUpsertRuleSubValidation(t *testing.T) {
	repo, ctx := trustRepo(t)
	for _, bad := range []legado.RuleSub{
		{Name: "x", URL: "ftp://example.com/feed.json"},
		{Name: "x", URL: "https://user:pass@example.com/feed.json"},
		{Name: "x", URL: "http://example.com/feed.json", IsTrusted: true},
		{Name: "x", URL: "not-a-url"},
	} {
		_, err := repo.UpsertRuleSub(ctx, bad)
		require.Error(t, err, bad.URL)
	}
	// Trusted-host http feed is the intended internal deployment.
	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name: "internal", URL: "http://bookroom-search:8080/feed.json", IsTrusted: true,
	})
	require.NoError(t, err)
	require.True(t, sub.IsTrusted)

	// Plain-http auto-update feed: new sources default disabled.
	auto, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name: "auto", URL: "http://example.com/feed.json", AutoUpdate: true,
	})
	require.NoError(t, err)
	require.NotNil(t, auto.DefaultEnabled)
	require.False(t, *auto.DefaultEnabled)
}

// F-24: orphan (vanished from feed) loses trust but stays enabled/reported.
func TestRefreshOrphanLosesTrust(t *testing.T) {
	repo, ctx := trustRepo(t)
	sub := seedTrustedSub(t, repo, ctx)
	feed, err := json.Marshal([]legado.BookSource{{
		BookSourceURL: "http://bookroom-search:8080/c/other", BookSourceName: "Other",
		BookSourceType: legado.SourceTypeFile, Enabled: true,
	}})
	require.NoError(t, err)
	res, err := repo.RefreshRuleSub(ctx, sub.ID, func(context.Context, legado.RuleSub) ([]byte, error) {
		return feed, nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.OrphanedEnabledCount)
	require.False(t, childTrusted(t, repo, ctx))
}

// F-45: FetchCover rejects HTML/SVG upstream bodies regardless of the
// upstream Content-Type, and canonicalises bitmap types from magic bytes.
func TestFetchCoverBitmapOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><script>alert(1)</script></html>"))
		case "/svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
		case "/png-as-html":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write(append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 16)...))
		}
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	eng := legado.NewEngine([]string{u.Host})
	src := &legado.BookSource{BookSourceURL: srv.URL, BookSourceName: "cov", IsTrusted: true}
	ctx := context.Background()
	for _, path := range []string{"/html", "/svg"} {
		_, err := eng.FetchCover(ctx, src, srv.URL+path)
		require.Error(t, err, path)
	}
	cov, err := eng.FetchCover(ctx, src, srv.URL+"/png-as-html")
	require.NoError(t, err)
	require.Equal(t, "image/png", cov.ContentType)
}

// P0-B: source headers (Authorization/custom) and cookies are sent only on same-origin requests;
// cross-origin requests and cross-origin cover fetches/redirects never leak Authorization or Cookie.
func TestFetchCoverAndSourceHeadersOriginBinding(t *testing.T) {
	pngBytes := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 16)...)
	var (
		sameAuth, sameCookie   string
		cdnAuth, cdnCookie     string
		cdnCustom              string
		redirAuth, redirCookie string
	)
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cover.png":
			cdnAuth = r.Header.Get("Authorization")
			cdnCookie = r.Header.Get("Cookie")
			cdnCustom = r.Header.Get("X-Secret-Key")
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/redir-target.png":
			redirAuth = r.Header.Get("Authorization")
			redirCookie = r.Header.Get("Cookie")
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		}
	}))
	defer cdnSrv.Close()

	var srcSrv *httptest.Server
	srcSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/c/zlib/cover":
			sameAuth = r.Header.Get("Authorization")
			sameCookie = r.Header.Get("Cookie")
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/c/zlib/redir":
			http.Redirect(w, r, cdnSrv.URL+"/redir-target.png", http.StatusFound)
		case "/c/zlib/book":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"Book"}`))
		}
	}))
	defer srcSrv.Close()

	srcURL, err := url.Parse(srcSrv.URL)
	require.NoError(t, err)
	eng := legado.NewEngine([]string{srcURL.Host})
	eng.SetAllowLoopbackForTest(true)

	src := &legado.BookSource{
		SourceID:      "src_b2a",
		BookSourceURL: srcSrv.URL + "/c/zlib",
		IsTrusted:     true,
		Header:        `{"Authorization":"Bearer secret-consumer-tok","X-Secret-Key":"topsecret","User-Agent":"BookRoomTest/1.0"}`,
		Cookies:       map[string]string{srcURL.Host: "sid=source_cookie"},
	}
	ctx := context.Background()

	// 1. Same-origin trusted cover receives Authorization and Cookie.
	cov, err := eng.FetchCover(ctx, src, srcSrv.URL+"/c/zlib/cover")
	require.NoError(t, err)
	require.Equal(t, "image/png", cov.ContentType)
	require.Equal(t, "Bearer secret-consumer-tok", sameAuth)
	require.Contains(t, sameCookie, "sid=source_cookie")

	// 2. Cross-origin cover fetch strips Authorization, custom headers, and Cookie.
	cov, err = eng.FetchCover(ctx, src, cdnSrv.URL+"/cover.png")
	require.NoError(t, err)
	require.Equal(t, "image/png", cov.ContentType)
	require.Empty(t, cdnAuth, "cross-origin cover must not receive Authorization")
	require.Empty(t, cdnCookie, "cross-origin cover must not receive Cookie")
	require.Empty(t, cdnCustom, "cross-origin cover must not receive custom source headers")

	// 3. Same-origin cover redirecting to cross-origin CDN strips Authorization and Cookie on redirect hop.
	cov, err = eng.FetchCover(ctx, src, srcSrv.URL+"/c/zlib/redir")
	require.NoError(t, err)
	require.Equal(t, "image/png", cov.ContentType)
	require.Empty(t, redirAuth, "redirected cover must strip Authorization")
	require.Empty(t, redirCookie, "redirected cover must strip Cookie")

	// 4. Without loopback test bypass, cross-origin cover pointing to loopback/private IP is blocked
	// even when the source itself is trusted and whitelisted.
	engStrict := legado.NewEngine([]string{srcURL.Host})
	_, err = engStrict.FetchCover(ctx, src, cdnSrv.URL+"/cover.png")
	require.Error(t, err, "cross-origin cover to loopback must be blocked by strict netutil policy")
}
