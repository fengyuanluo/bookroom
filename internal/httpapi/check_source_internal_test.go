package httpapi

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/legado"
	"bookroom/internal/netutil"
)

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

func TestParseSourceCheckOptionsModes(t *testing.T) {
	deep := parseSourceCheckOptions(&api.LegadoSourceCheckRequest{})
	require.Equal(t, "deep", deep.Mode)
	require.True(t, deep.CheckSearch && deep.CheckDiscovery && deep.CheckInfo && deep.CheckCategory && deep.CheckContent)
	require.Equal(t, 180*time.Second, deep.Timeout)
	require.Zero(t, deep.HostFailThreshold)

	quickMode := api.Quick
	quick := parseSourceCheckOptions(&api.LegadoSourceCheckRequest{Mode: &quickMode})
	require.Equal(t, "quick", quick.Mode)
	require.True(t, quick.CheckSearch && quick.CheckInfo && quick.CheckCategory)
	require.False(t, quick.CheckDiscovery)
	require.False(t, quick.CheckContent)
	require.Equal(t, 3, quick.HostFailThreshold)
	require.Zero(t, quick.TotalBudget)

	searchOnlyMode := api.SearchOnly
	searchOnly := parseSourceCheckOptions(&api.LegadoSourceCheckRequest{
		Mode: &searchOnlyMode, Concurrency: intPtr(99), HostFailThreshold: intPtr(0), TotalBudgetSeconds: intPtr(99999),
	})
	require.Equal(t, "search_only", searchOnly.Mode)
	require.True(t, searchOnly.CheckSearch)
	require.False(t, searchOnly.CheckDiscovery || searchOnly.CheckInfo || searchOnly.CheckCategory || searchOnly.CheckContent)
	require.Equal(t, 32, searchOnly.Concurrency)
	require.Equal(t, 0, searchOnly.HostFailThreshold)
	require.Equal(t, 3600*time.Second, searchOnly.TotalBudget)

	overrides := parseSourceCheckOptions(&api.LegadoSourceCheckRequest{
		Mode: &quickMode, CheckDomain: boolPtr(true), CheckSearch: boolPtr(false),
	})
	require.True(t, overrides.CheckSearch, "quick mode forces Search+Info+Toc on")
	require.True(t, overrides.CheckInfo && overrides.CheckCategory)
	require.True(t, overrides.CheckDomain, "explicit check flags outside mode scope are preserved")
}

func TestCheckSourceBookEmptyBookURLAndStaticExploreNoRPC(t *testing.T) {
	s := &Server{}

	inv := newCheckInvalidCollector()
	s.checkSourceBook(context.Background(), &legado.BookSource{}, "", true, sourceCheckOptions{CheckInfo: true}, inv)
	require.Equal(t, []string{"搜索失效"}, inv.list())

	inv = newCheckInvalidCollector()
	s.checkSourceBook(context.Background(), &legado.BookSource{}, "", false, sourceCheckOptions{CheckInfo: true}, inv)
	require.Equal(t, []string{"发现失效"}, inv.list())

	// Static exploreUrl with no URL-bearing kind must resolve without any worker RPC (Worker is nil).
	src := &legado.BookSource{
		SourceID:        "static-only",
		BookSourceName:  "Static",
		BookSourceURL:   "https://example.com",
		ExploreURL:      "分类",
		BookSourceGroup: "g",
	}
	res := s.checkSingleLegadoSource(context.Background(), src, sourceCheckOptions{
		Timeout: 5 * time.Second, CheckDiscovery: true,
	}, nil)
	require.False(t, res.Ok)
	require.Equal(t, []string{"发现规则为空"}, res.InvalidGroups)
	require.Equal(t, "g,发现规则为空", res.Group)
}

func TestClassifyCheckErrorTyped(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"timeout-problem", &legado.UpstreamProblem{Status: 504, Code: "timeout", Detail: "timed out"}, "校验超时"},
		{"unsupported-browser", fmt.Errorf("%w: webview", legado.ErrUnsupportedBrowser), "js失效"},
		{"ssrf-blocked", fmt.Errorf("dial: %w", netutil.ErrBlocked), "网站失效"},
		{"deadline", context.DeadlineExceeded, "校验超时"},
		{"canceled", context.Canceled, "校验超时"},
		{"fallback-script", fmt.Errorf("goja script failure"), "js失效"},
		{"fallback-network", fmt.Errorf("dial tcp refused"), "网站失效"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			classifyCheckError(tc.err, func(tok string) { got = append(got, tok) })
			require.Equal(t, []string{tc.want}, got)
		})
	}
}

func TestAuthRateLimiterHardCapAndPeekBounded(t *testing.T) {
	l := newAuthRateLimiter()
	defer l.Close()
	for i := 0; i < authLimiterMaxEntries/2+32; i++ {
		l.allowTwo("a-"+strconv.Itoa(i), 2, time.Second, "b-"+strconv.Itoa(i), 2, time.Second)
	}
	l.mu.Lock()
	n := len(l.buckets)
	l.mu.Unlock()
	require.LessOrEqual(t, n, authLimiterMaxEntries)

	for i := 0; i < 64; i++ {
		l.peekTwo("p1-"+strconv.Itoa(i), 2, time.Second, "p2-"+strconv.Itoa(i), 2, time.Second)
	}
	l.mu.Lock()
	n = len(l.buckets)
	l.mu.Unlock()
	require.LessOrEqual(t, n, authLimiterMaxEntries)
}
