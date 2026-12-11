package legado_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/store"
)

func buildRealisticRuleSubSources(count int, bumpLastUpdateIdx int) []legado.BookSource {
	out := make([]legado.BookSource, 0, count)
	for i := 0; i < count; i++ {
		// Deterministic mixed-entropy tokens produce ~6x gzip compression (realistic vs RulePad).
		var toks [6]string
		for k := 0; k < 6; k++ {
			sum := sha256.Sum256([]byte(fmt.Sprintf("src:%d:blk:%d", i, k)))
			toks[k] = hex.EncodeToString(sum[:])
		}
		lastUpd := int64(1700000000 + i)
		if i == bumpLastUpdateIdx {
			lastUpd += 999
		}
		out = append(out, legado.BookSource{
			BookSourceName:    fmt.Sprintf("书源-%04d-%s", i, toks[0][:6]),
			BookSourceURL:     fmt.Sprintf("https://src-%04d-%s.example.com", i, toks[1][:8]),
			BookSourceGroup:   "玄幻,都市",
			BookSourceType:    legado.SourceTypeText,
			Enabled:           true,
			EnabledExplore:    true,
			BookSourceComment: fmt.Sprintf("notes/%s/%s/%s/%s", toks[2], toks[3], toks[4], toks[5]),
			ExploreURL:        fmt.Sprintf("玄幻::/cat/%s/{{page}}\n都市::/cat/%s/{{page}}", toks[0][:10], toks[1][:10]),
			SearchURL:         fmt.Sprintf("/search/%s?q={{key}}&p={{page}}", toks[2][:12]),
			RuleSearch: &legado.SearchRule{
				BookList:    ".item-" + toks[3][:8],
				Name:        "h3.title@text#" + toks[4][:8],
				Author:      ".author@text",
				BookURL:     "a@href",
				CoverURL:    "img@data-src",
				LastChapter: ".last@text",
				Intro:       toks[5],
			},
			RuleBookInfo: &legado.BookInfoRule{
				Name:   "h1@text",
				Author: ".author@text",
				Intro:  ".intro-" + toks[0][:12] + "@html",
				TocURL: ".toc-" + toks[1][:10] + "@href",
			},
			RuleToc: &legado.TocRule{
				ChapterList: ".chapter-" + toks[2][:8],
				ChapterName: "a@text",
				ChapterURL:  "a@href",
			},
			RuleContent: &legado.ContentRule{
				Content:      "#content-" + toks[3][:10] + "@html",
				ReplaceRegex: "##" + toks[4][:16],
			},
			LastUpdateTime: lastUpd,
		})
	}
	return out
}

func TestRefreshRuleSubSingleTxPrepareETagAndDiffOnly(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rulesub-perf.db"))
	require.NoError(t, err)
	defer st.Close()

	// Verify WAL journal_size_limit PRAGMA was configured on Open.
	var jsl int64
	require.NoError(t, st.W.QueryRowContext(ctx, `PRAGMA journal_size_limit`).Scan(&jsl))
	assert.Equal(t, int64(67108864), jsl)

	const totalSources = 3907
	feedV1, err := json.Marshal(buildRealisticRuleSubSources(totalSources, -1))
	require.NoError(t, err)
	feedV2, err := json.Marshal(buildRealisticRuleSubSources(totalSources, 42))
	require.NoError(t, err)

	var version atomic.Int32
	version.Store(1)
	var etagHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := version.Load()
		etag := fmt.Sprintf(`"feed-v%d"`, v)
		if r.Header.Get("If-None-Match") == etag {
			etagHits.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etag)
		if v == 1 {
			_, _ = w.Write(feedV1)
		} else {
			_, _ = w.Write(feedV2)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	repo := legado.NewRepo(st, []string{u.Host})
	eng := legado.NewEngine([]string{u.Host})
	eng.SetAllowLoopbackForTest(true)

	defFalse := false
	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:           "Realistic 3907",
		URL:            srv.URL + "/sub.json",
		DefaultEnabled: &defFalse,
	})
	require.NoError(t, err)

	// 1. Initial refresh: single transaction + single prepared statement + 3907 rows affected.
	res1, err := repo.RefreshRuleSubConditional(ctx, sub.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	require.Equal(t, totalSources, res1.Imported)
	require.False(t, res1.NotModified)
	txs, preps, rows := repo.DebugRefreshCounts()
	require.Equal(t, int64(1), txs, "entire batch must use exactly one SQLite transaction")
	require.Equal(t, int64(1), preps, "entire batch must prepare the UPSERT statement once")
	require.Equal(t, int64(totalSources), rows)

	// 2. Second refresh with matching ETag returns 304 -> zero DB source writes, zero new tx/prepare.
	res2, err := repo.RefreshRuleSubConditional(ctx, sub.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	require.True(t, res2.NotModified)
	require.Equal(t, int32(1), etagHits.Load())
	txs2, preps2, rows2 := repo.DebugRefreshCounts()
	require.Equal(t, int64(1), txs2)
	require.Equal(t, int64(1), preps2)
	require.Equal(t, int64(totalSources), rows2)

	// 3. Third refresh with ONLY source #42 changed -> updates ONLY 1 row in SQLite (3906 skipped).
	version.Store(2)
	res3, err := repo.RefreshRuleSubConditional(ctx, sub.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	require.False(t, res3.NotModified)
	require.Equal(t, totalSources, res3.Imported)
	require.Equal(t, totalSources-1, res3.Skipped)
	txs3, preps3, rows3 := repo.DebugRefreshCounts()
	require.Equal(t, int64(2), txs3)
	require.Equal(t, int64(2), preps3)
	require.Equal(t, int64(totalSources+1), rows3, "diff-only UPSERT must touch only the single modified row")
}

func TestRefreshRuleSubJS16MiBLimitAndFailureBackoff(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rulesub-js-cap.db"))
	require.NoError(t, err)
	defer st.Close()

	// Build a >16 MiB body (plain RuleSub allows <=64 MiB; sub.JS MUST reject >16 MiB).
	elem := `{"bookSourceName":"S","bookSourceUrl":"https://s.example.com","bookSourceType":0}`
	repeat := (17 << 20) / (len(elem) + 1)
	var bigBody []byte
	bigBody = append(bigBody, '[')
	for i := 0; i < repeat; i++ {
		if i > 0 {
			bigBody = append(bigBody, ',')
		}
		bigBody = append(bigBody, elem...)
	}
	bigBody = append(bigBody, ']')

	var failCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/over16.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(bigBody)
		case "/flaky.json":
			failCalls.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	repo := legado.NewRepo(st, nil)
	eng := newLoopbackTestEngine()

	// 1. Sub with sub.JS MUST fail at 16 MiB cap (not 64 MiB), persisting fail_count and backoff.
	jsSub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name: "JS Sub",
		URL:  srv.URL + "/over16.json",
		JS:   "result",
	})
	require.NoError(t, err)

	before := time.Now().Unix()
	_, err = repo.RefreshRuleSubConditional(ctx, jsSub.ID, eng.FetchRuleSubWithMeta)
	require.Error(t, err)
	require.Contains(t, err.Error(), "too large")

	// 2. Sub WITHOUT sub.JS MUST still succeed for the exact same >16 MiB body.
	plainSub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name: "Plain Sub",
		URL:  srv.URL + "/over16.json",
	})
	require.NoError(t, err)
	resPlain, err := repo.RefreshRuleSubConditional(ctx, plainSub.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	require.Greater(t, resPlain.Imported, 1000)

	// 3. Failure backoff prevents immediate retry on the next 10-minute tick.
	flakySub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:           "Flaky Sub",
		URL:            srv.URL + "/flaky.json",
		AutoUpdate:     true,
		UpdateInterval: 60,
	})
	require.NoError(t, err)
	_, err = repo.RefreshRuleSubConditional(ctx, flakySub.ID, eng.FetchRuleSubWithMeta)
	require.Error(t, err)

	subs, err := repo.ListRuleSubs(ctx)
	require.NoError(t, err)
	var recorded legado.RuleSub
	for _, s := range subs {
		if s.ID == flakySub.ID {
			recorded = s
		}
	}
	require.Equal(t, 1, recorded.FailCount)
	require.NotEmpty(t, recorded.LastError)
	require.GreaterOrEqual(t, recorded.NextRetryAt, before+1200)
	require.False(t, recorded.IsDueAutoUpdate(before+600), "next 10-min tick must NOT retry while backoff active")
	require.True(t, recorded.IsDueAutoUpdate(recorded.NextRetryAt), "tick at/after NextRetryAt must become eligible again")
}

func TestRuleSubConcurrentLockDeduplicatesWrites(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rulesub-lock.db"))
	require.NoError(t, err)
	defer st.Close()

	repo := legado.NewRepo(st, nil)
	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name: "Locked Sub",
		URL:  "https://locked.example.com/sub.json",
	})
	require.NoError(t, err)

	var fetches atomic.Int32
	feed := []byte(`[{"bookSourceName":"One","bookSourceUrl":"https://one.example.com","bookSourceType":0,"enabled":true}]`)

	var wg sync.WaitGroup
	results := make([]legado.RuleSubRefreshResult, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = repo.RefreshRuleSubConditional(ctx, sub.ID, func(ctx context.Context, s legado.RuleSub) (legado.RuleSubFetchResult, error) {
				fetches.Add(1)
				time.Sleep(40 * time.Millisecond)
				return legado.RuleSubFetchResult{Raw: feed, ETag: `"v1"`}, nil
			})
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, int32(2), fetches.Load())
	// Because the second caller acquires the per-sub lock AFTER the first committed body_sha256,
	// one caller imports and the second caller skips cleanly via body_sha256 unchanged check!
	txs, _, _ := repo.DebugRefreshCounts()
	require.Equal(t, int64(1), txs, "serialized second caller must observe unchanged body_sha256 and skip duplicate tx")
	require.True(t, results[0].NotModified != results[1].NotModified)
}
