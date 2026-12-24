package legado_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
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

	// Verify 16 MiB WAL journal_size_limit PRAGMA was configured on Open.
	var jsl int64
	require.NoError(t, st.W.QueryRowContext(ctx, `PRAGMA journal_size_limit`).Scan(&jsl))
	assert.Equal(t, int64(16777216), jsl)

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

	// 1. Initial refresh: 3907 sources committed in <=500-row chunked txs (ceil(3907/500)=8 chunks), 1 prepare per chunk.
	const expectedChunks = (totalSources + 499) / 500
	res1, err := repo.RefreshRuleSubConditional(ctx, sub.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	require.Equal(t, totalSources, res1.Imported)
	require.Equal(t, 0, res1.Updated)
	require.Equal(t, 0, res1.Unchanged)
	require.False(t, res1.NotModified)
	txs, preps, rows := repo.DebugRefreshCounts()
	require.Equal(t, int64(expectedChunks), txs, "batch must commit once per <=500-row chunk")
	require.Equal(t, int64(expectedChunks), preps, "each chunk transaction must prepare the UPSERT statement once")
	require.Equal(t, int64(totalSources), rows)

	// 2. Second refresh with matching ETag returns 304 -> zero DB source writes, zero new tx/prepare.
	res2, err := repo.RefreshRuleSubConditional(ctx, sub.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	require.True(t, res2.NotModified)
	require.Equal(t, int32(1), etagHits.Load())
	txs2, preps2, rows2 := repo.DebugRefreshCounts()
	require.Equal(t, int64(expectedChunks), txs2)
	require.Equal(t, int64(expectedChunks), preps2)
	require.Equal(t, int64(totalSources), rows2)

	// 3. Third refresh with ONLY source #42 changed -> updates ONLY 1 row in SQLite (3906 unchanged).
	version.Store(2)
	res3, err := repo.RefreshRuleSubConditional(ctx, sub.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	require.False(t, res3.NotModified)
	require.Equal(t, 0, res3.Imported)
	require.Equal(t, 1, res3.Updated)
	require.Equal(t, totalSources-1, res3.Unchanged)
	require.Equal(t, totalSources-1, res3.Skipped)
	txs3, preps3, rows3 := repo.DebugRefreshCounts()
	require.Equal(t, int64(expectedChunks*2), txs3)
	require.Equal(t, int64(expectedChunks*2), preps3)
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
		case "/over16.json", "/over16-plain.json":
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
		URL:  srv.URL + "/over16-plain.json",
	})
	require.NoError(t, err)
	resPlain, err := repo.RefreshRuleSubConditional(ctx, plainSub.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	require.Equal(t, 1, resPlain.Imported)
	require.Greater(t, resPlain.Duplicates, 1000)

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

func TestRuleSubDedupOwnershipIsolationPatchAndCleanup(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rulesub-ownership.db"))
	require.NoError(t, err)
	defer st.Close()

	var trustedSrvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/subA.json":
			// Duplicate URL within same feed -> last entry ("Last Wins") must be kept, Duplicates=2.
			_, _ = fmt.Fprintf(w, `[
				{"bookSourceName":"First Dup","bookSourceUrl":"%s/dup","bookSourceType":0,"enabled":true},
				{"bookSourceName":"Shared Owner A","bookSourceUrl":"https://shared.example.com","bookSourceType":0,"enabled":true},
				{"bookSourceName":"Middle Dup","bookSourceUrl":"%s/dup","bookSourceType":0,"enabled":true},
				{"bookSourceName":"Last Wins","bookSourceUrl":"%s/dup","bookSourceGroup":"精品","bookSourceType":0,"enabled":true},
				{"bookSourceName":"To Prune","bookSourceUrl":"https://prune.example.com","bookSourceType":0,"enabled":true}
			]`, trustedSrvURL, trustedSrvURL, trustedSrvURL)
		case "/subA-v2.json":
			_, _ = fmt.Fprintf(w, `[
				{"bookSourceName":"Shared Owner A","bookSourceUrl":"https://shared.example.com","bookSourceType":0,"enabled":true},
				{"bookSourceName":"Last Wins","bookSourceUrl":"%s/dup","bookSourceGroup":"精品","bookSourceType":0,"enabled":true}
			]`, trustedSrvURL)
		case "/subB.json":
			// Attempts to hijack https://shared.example.com owned by subA, claims unowned legacy, plus unique URL.
			_, _ = w.Write([]byte(`[
				{"bookSourceName":"Hijacker Name","bookSourceUrl":"https://shared.example.com","bookSourceGroup":"窃取","bookSourceType":0,"enabled":true},
				{"bookSourceName":"Claimed Legacy","bookSourceUrl":"https://legacy-unowned.example.com","bookSourceType":0,"enabled":true},
				{"bookSourceName":"SubB Unique Disabled","bookSourceUrl":"https://subb-disabled.example.com","bookSourceType":0,"enabled":true},
				{"bookSourceName":"SubB Enabled Kept","bookSourceUrl":"https://subb-enabled.example.com","bookSourceType":0,"enabled":true}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	trustedSrvURL = srv.URL

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	repo := legado.NewRepo(st, []string{u.Host})
	eng := legado.NewEngine([]string{u.Host})
	eng.SetAllowLoopbackForTest(true)

	// Manual source (`sub_id=''` and `origin_sub_id=''`) must NEVER be hijacked by a subscription (S6-13).
	_, err = repo.UpsertSource(ctx, legado.BookSource{
		BookSourceName: "Unowned Legacy",
		BookSourceURL:  "https://legacy-unowned.example.com",
		BookSourceType: legado.SourceTypeText,
		Enabled:        false,
	}, false)
	require.NoError(t, err)

	defFalse := false
	subA, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:           "Sub A",
		URL:            srv.URL + "/subA.json",
		IsTrusted:      true,
		DefaultEnabled: &defFalse,
	})
	require.NoError(t, err)

	resA, err := repo.RefreshRuleSubConditional(ctx, subA.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	assert.Equal(t, 3, resA.Imported)
	assert.Equal(t, 2, resA.Duplicates)
	assert.Equal(t, 0, resA.Updated)
	assert.Equal(t, 0, resA.Conflicts)

	// Verify last duplicate won AND trusted sub marked URL matching TrustedSourceHosts as is_trusted=1.
	dupSrc, err := repo.GetSource(ctx, legado.SourceIDFromURL(srv.URL+"/dup"))
	require.NoError(t, err)
	require.NotNil(t, dupSrc)
	assert.Equal(t, "Last Wins", dupSrc.BookSourceName)
	assert.Equal(t, "精品", dupSrc.BookSourceGroup)
	assert.True(t, dupSrc.IsTrusted)
	assert.Equal(t, subA.ID, dupSrc.SubID)

	// Capture raw_json before PatchSource to verify PatchSource only updates patched columns.
	var beforeTrusted int
	var beforeSubID, beforeRawJSON string
	require.NoError(t, st.R.QueryRowContext(ctx,
		`SELECT is_trusted, sub_id, raw_json FROM legado_sources WHERE source_id = ?`, dupSrc.SourceID).
		Scan(&beforeTrusted, &beforeSubID, &beforeRawJSON))
	assert.Equal(t, 1, beforeTrusted)

	en := true
	newName := "Patched Custom Name"
	emptyGroup := ""
	patched, err := repo.PatchSource(ctx, dupSrc.SourceID, legado.SourcePatch{
		Enabled:         &en,
		BookSourceName:  &newName,
		BookSourceGroup: &emptyGroup,
	})
	require.NoError(t, err)
	require.NotNil(t, patched)
	assert.True(t, patched.Enabled)
	assert.True(t, patched.IsTrusted, "PatchSource must preserve is_trusted=1")
	assert.Equal(t, subA.ID, patched.SubID, "PatchSource must preserve sub_id")
	assert.Equal(t, "Patched Custom Name", patched.BookSourceName)
	assert.Equal(t, "", patched.BookSourceGroup)

	var afterTrusted int
	var afterSubID, afterRawJSON string
	require.NoError(t, st.R.QueryRowContext(ctx,
		`SELECT is_trusted, sub_id, raw_json FROM legado_sources WHERE source_id = ?`, dupSrc.SourceID).
		Scan(&afterTrusted, &afterSubID, &afterRawJSON))
	assert.Equal(t, 1, afterTrusted)
	assert.Equal(t, subA.ID, afterSubID)
	assert.Equal(t, beforeRawJSON, afterRawJSON, "PatchSource must NOT rewrite raw_json")

	patchedPage, err := repo.ListSourcesSummary(ctx, legado.SourceFilter{Limit: 2, Offset: 0, Query: "Patched"})
	require.NoError(t, err)
	assert.Equal(t, 1, patchedPage.Total)
	require.Len(t, patchedPage.Items, 1)
	assert.Equal(t, dupSrc.SourceID, patchedPage.Items[0].SourceID)
	assert.True(t, patchedPage.Items[0].IsTrusted)

	// SubB tries to overwrite shared URL owned by subA and manual legacy source -> both counted as conflicts.
	subB, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:           "Sub B",
		URL:            srv.URL + "/subB.json",
		DefaultEnabled: &defFalse,
	})
	require.NoError(t, err)
	resB, err := repo.RefreshRuleSubConditional(ctx, subB.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	assert.Equal(t, 2, resB.Imported)
	assert.Equal(t, 0, resB.Updated)
	assert.Equal(t, 2, resB.Conflicts)

	sharedSrc, err := repo.GetSource(ctx, legado.SourceIDFromURL("https://shared.example.com"))
	require.NoError(t, err)
	assert.Equal(t, subA.ID, sharedSrc.SubID)
	assert.Equal(t, "Shared Owner A", sharedSrc.BookSourceName)

	manualPreserved, err := repo.GetSource(ctx, legado.SourceIDFromURL("https://legacy-unowned.example.com"))
	require.NoError(t, err)
	assert.Equal(t, "", manualPreserved.SubID)
	assert.Equal(t, "Unowned Legacy", manualPreserved.BookSourceName)

	// Editing defaultEnabled via UpsertRuleSub on existing ID must update defaultEnabled without losing ETag.
	defTrue := true
	updatedSubA, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		ID:             subA.ID,
		Name:           subA.Name,
		URL:            srv.URL + "/subA-v2.json",
		IsTrusted:      true,
		DefaultEnabled: &defTrue,
	})
	require.NoError(t, err)
	require.NotNil(t, updatedSubA.DefaultEnabled)
	assert.True(t, *updatedSubA.DefaultEnabled)

	// Refresh subA-v2 with PruneRemoved=true deletes disabled removed https://prune.example.com.
	resPrune, err := repo.RefreshRuleSubConditionalWithOptions(ctx, subA.ID, eng.FetchRuleSubWithMeta, legado.RuleSubRefreshOptions{PruneRemoved: true})
	require.NoError(t, err)
	assert.Equal(t, 1, resPrune.Pruned)
	prunedSrc, err := repo.GetSource(ctx, legado.SourceIDFromURL("https://prune.example.com"))
	require.NoError(t, err)
	assert.Nil(t, prunedSrc)

	// Enable one SubB source manually + add a book var to an unenabled SubB source, then DeleteRuleSubWithOptions(..., true).
	subBEnabledID := legado.SourceIDFromURL("https://subb-enabled.example.com")
	_, err = repo.PatchSource(ctx, subBEnabledID, legado.SourcePatch{Enabled: &en})
	require.NoError(t, err)
	subBDisabledID := legado.SourceIDFromURL("https://subb-disabled.example.com")
	require.NoError(t, repo.UpdateSourceState(ctx, subBDisabledID, legado.SourceState{
		Variables: map[string]string{"bookVar:https://book/1": "v1"},
	}))

	deletedCnt, err := repo.DeleteRuleSubWithOptions(ctx, subB.ID, true)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deletedCnt) // ONLY subb-disabled (origin_sub_id=subB); legacy-unowned MUST NOT be deleted
	disabledAfter, err := repo.GetSource(ctx, subBDisabledID)
	require.NoError(t, err)
	assert.Nil(t, disabledAfter)
	legacyAfter, err := repo.GetSource(ctx, legado.SourceIDFromURL("https://legacy-unowned.example.com"))
	require.NoError(t, err)
	require.NotNil(t, legacyAfter, "manual/legacy source claimed by subscription MUST survive cleanupSources=true")
	assert.Equal(t, "", legacyAfter.SubID)
	enabledAfter, err := repo.GetSource(ctx, subBEnabledID)
	require.NoError(t, err)
	require.NotNil(t, enabledAfter)
	assert.True(t, enabledAfter.Enabled)
	assert.Equal(t, "", enabledAfter.SubID, "deleted subscription must detach manually enabled sources")

	// Verify ListSourcesSummary pagination & filtering returns lightweight rows without raw rules.
	page, err := repo.ListSourcesSummary(ctx, legado.SourceFilter{Limit: 2, Offset: 0, Query: "Last Wins"})
	require.NoError(t, err)
	assert.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, dupSrc.SourceID, page.Items[0].SourceID)
	assert.True(t, page.Items[0].IsTrusted)
}

func TestRuleSubCleanupAndPrunePreserveManualAndSharedSources(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rulesub-round3-preserve.db"))
	require.NoError(t, err)
	defer st.Close()

	var subAVersion atomic.Int32
	subAVersion.Store(1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/subA.json":
			if subAVersion.Load() == 1 {
				w.Header().Set("ETag", `"a-v1"`)
				_, _ = w.Write([]byte(`[
					{"bookSourceName":"Shared A","bookSourceUrl":"https://shared.example.com","bookSourceType":0,"enabled":true},
					{"bookSourceName":"Manual Claimed By A","bookSourceUrl":"https://manual.example.com","bookSourceType":0,"enabled":true},
					{"bookSourceName":"Exclusive Dropped","bookSourceUrl":"https://exclusive-drop.example.com","bookSourceType":0,"enabled":true},
					{"bookSourceName":"Exclusive Kept","bookSourceUrl":"https://exclusive-keep.example.com","bookSourceType":0,"enabled":true}
				]`))
			} else {
				// v2 drops shared, manual, and exclusive-drop -> only exclusive-keep stays!
				w.Header().Set("ETag", `"a-v2"`)
				_, _ = w.Write([]byte(`[
					{"bookSourceName":"Exclusive Kept v2","bookSourceUrl":"https://exclusive-keep.example.com","bookSourceType":0,"enabled":true}
				]`))
			}
		case "/subB.json":
			etag := `"b-v1"`
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			_, _ = w.Write([]byte(`[
				{"bookSourceName":"Shared B","bookSourceUrl":"https://shared.example.com","bookSourceType":0,"enabled":true}
			]`))
		case "/subC.json":
			w.Header().Set("ETag", `"c-v1"`)
			_, _ = w.Write([]byte(`[
				{"bookSourceName":"Exclusive Kept","bookSourceUrl":"https://exclusive-keep.example.com","bookSourceType":0,"enabled":true}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	repo := legado.NewRepo(st, []string{u.Host})
	eng := legado.NewEngine([]string{u.Host})
	eng.SetAllowLoopbackForTest(true)

	// 1. Hand-imported manual source (origin_sub_id = "", sub_id = "").
	_, err = repo.UpsertSource(ctx, legado.BookSource{
		BookSourceName: "User Manual Source",
		BookSourceURL:  "https://manual.example.com",
		BookSourceType: legado.SourceTypeText,
		Enabled:        false,
	}, false)
	require.NoError(t, err)

	defFalse := false
	subA, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "Sub A", URL: srv.URL + "/subA.json", DefaultEnabled: &defFalse})
	require.NoError(t, err)
	subB, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "Sub B", URL: srv.URL + "/subB.json", DefaultEnabled: &defFalse})
	require.NoError(t, err)

	// SubA imports shared, exclusive-drop, exclusive-keep; manual source is protected as a conflict (S6-13).
	resA1, err := repo.RefreshRuleSubConditional(ctx, subA.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	require.Equal(t, 3, resA1.Imported)
	require.Equal(t, 0, resA1.Updated)
	require.Equal(t, 1, resA1.Conflicts)

	// SubB tries to import https://shared.example.com -> conflict recorded + saves ETag/SHA.
	resB1, err := repo.RefreshRuleSubConditional(ctx, subB.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	require.Equal(t, 1, resB1.Conflicts)

	var subBEtagBefore, subBSHABefore string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT etag, body_sha256 FROM legado_rule_subs WHERE id = ?`, subB.ID).Scan(&subBEtagBefore, &subBSHABefore))
	require.NotEmpty(t, subBEtagBefore)
	require.NotEmpty(t, subBSHABefore)

	// 2. Prune SubA (v2 drops manual, shared, and exclusive-drop):
	//    - exclusive-drop MUST be pruned (Pruned=1)
	//    - manual MUST NOT be pruned (origin_sub_id='')
	//    - shared MUST NOT be pruned AND SubB's ETag/SHA MUST be cleared so SubB adopts it on next refresh!
	subAVersion.Store(2)
	resA2, err := repo.RefreshRuleSubConditionalWithOptions(ctx, subA.ID, eng.FetchRuleSubWithMeta, legado.RuleSubRefreshOptions{PruneRemoved: true})
	require.NoError(t, err)
	assert.Equal(t, 1, resA2.Pruned, "only exclusive origin_sub_id=subA non-shared URL may be pruned")

	droppedSrc, err := repo.GetSource(ctx, legado.SourceIDFromURL("https://exclusive-drop.example.com"))
	require.NoError(t, err)
	assert.Nil(t, droppedSrc)

	manualAfterPrune, err := repo.GetSource(ctx, legado.SourceIDFromURL("https://manual.example.com"))
	require.NoError(t, err)
	require.NotNil(t, manualAfterPrune, "manual source MUST survive pruneRemoved=true")

	sharedAfterPrune, err := repo.GetSource(ctx, legado.SourceIDFromURL("https://shared.example.com"))
	require.NoError(t, err)
	require.NotNil(t, sharedAfterPrune, "shared URL MUST survive pruneRemoved=true")
	assert.Equal(t, "", sharedAfterPrune.SubID)

	var subBEtagCleared, subBSHACleared string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT etag, body_sha256 FROM legado_rule_subs WHERE id = ?`, subB.ID).Scan(&subBEtagCleared, &subBSHACleared))
	assert.Equal(t, "", subBEtagCleared, "conflicting sub ETag MUST be cleared when shared owner releases row")
	assert.Equal(t, "", subBSHACleared, "conflicting sub body_sha256 MUST be cleared when shared owner releases row")

	// SubB refreshes with unchanged upstream -> NOT 304 (since ETag/SHA cleared), cleanly adopts Shared B!
	resB2, err := repo.RefreshRuleSubConditional(ctx, subB.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	assert.False(t, resB2.NotModified)
	assert.Equal(t, 1, resB2.Updated)
	assert.Equal(t, 0, resB2.Conflicts)
	sharedOwnedByB, err := repo.GetSource(ctx, legado.SourceIDFromURL("https://shared.example.com"))
	require.NoError(t, err)
	require.NotNil(t, sharedOwnedByB)
	assert.Equal(t, subB.ID, sharedOwnedByB.SubID)
	assert.Equal(t, "Shared B", sharedOwnedByB.BookSourceName)

	// 3. Also test DeleteRuleSubWithOptions(subA, cleanupSources=true) when SubC conflicts on exclusive-keep (not deleted if shared, manual kept)!
	subC, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "Sub C", URL: srv.URL + "/subC.json", DefaultEnabled: &defFalse})
	require.NoError(t, err)
	require.NotEqual(t, subA.ID, subC.ID)
	resC1, err := repo.RefreshRuleSubConditional(ctx, subC.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	assert.Equal(t, 1, resC1.Conflicts)

	deletedA, err := repo.DeleteRuleSubWithOptions(ctx, subA.ID, true)
	require.NoError(t, err)
	assert.Equal(t, int64(0), deletedA)
	keptShared, err := repo.GetSource(ctx, legado.SourceIDFromURL("https://exclusive-keep.example.com"))
	require.NoError(t, err)
	require.NotNil(t, keptShared, "shared URL MUST survive DeleteRuleSubWithOptions(..., cleanupSources=true)")
	assert.Equal(t, "", keptShared.SubID)

	var subCEtag, subCSHA string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT etag, body_sha256 FROM legado_rule_subs WHERE id = ?`, subC.ID).Scan(&subCEtag, &subCSHA))
	assert.Equal(t, "", subCEtag)
	assert.Equal(t, "", subCSHA)
}

func TestRuleSubDeleteDetachesSourcesAndReclaimsDeletedOwner(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rulesub-round3-detach.db"))
	require.NoError(t, err)
	defer st.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/feed.json":
			_, _ = w.Write([]byte(`[
				{"bookSourceName":"Src One","bookSourceUrl":"https://one-detach.example.com","bookSourceType":0,"enabled":true}
			]`))
		case "/ghost.json":
			_, _ = w.Write([]byte(`[
				{"bookSourceName":"Ghost Adopted","bookSourceUrl":"https://ghost-owner.example.com","bookSourceType":0,"enabled":true}
			]`))
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	repo := legado.NewRepo(st, []string{u.Host})
	eng := legado.NewEngine([]string{u.Host})
	eng.SetAllowLoopbackForTest(true)

	defFalse := false
	sub1, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "Sub 1", URL: srv.URL + "/feed.json", DefaultEnabled: &defFalse})
	require.NoError(t, err)
	_, err = repo.RefreshRuleSubConditional(ctx, sub1.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)

	// Default DeleteRuleSub (cleanupSources=false) MUST always clear sub_id=''!
	require.NoError(t, repo.DeleteRuleSub(ctx, sub1.ID))
	s1After, err := repo.GetSource(ctx, legado.SourceIDFromURL("https://one-detach.example.com"))
	require.NoError(t, err)
	require.NotNil(t, s1After)
	assert.Equal(t, "", s1After.SubID, "non-cleanup DeleteRuleSub MUST clear sub_id to ''")

	// Another subscription can immediately adopt the detached URL without conflict.
	sub2, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "Sub 2", URL: srv.URL + "/feed.json", DefaultEnabled: &defFalse})
	require.NoError(t, err)
	res2, err := repo.RefreshRuleSubConditional(ctx, sub2.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	assert.Equal(t, 1, res2.Updated)
	assert.Equal(t, 0, res2.Conflicts)

	// Legacy row with sub_id pointing to a nonexistent subscription MUST also be treated as unowned on upsert!
	ghostSrc := legado.BookSource{
		SourceID:       legado.SourceIDFromURL("https://ghost-owner.example.com"),
		BookSourceName: "Ghost Legacy",
		BookSourceURL:  "https://ghost-owner.example.com",
		BookSourceType: legado.SourceTypeText,
		SubID:          "sub_nonexistent_legacy",
		Enabled:        true,
	}
	_, err = repo.UpsertSource(ctx, ghostSrc, false)
	require.NoError(t, err)
	_, err = st.W.ExecContext(ctx, `UPDATE legado_sources SET sub_id = 'sub_nonexistent_legacy' WHERE source_id = ?`, ghostSrc.SourceID)
	require.NoError(t, err)

	subGhost, err := repo.UpsertRuleSub(ctx, legado.RuleSub{Name: "Sub Adopter", URL: srv.URL + "/ghost.json", DefaultEnabled: &defFalse})
	require.NoError(t, err)
	resGhost, err := repo.RefreshRuleSubConditional(ctx, subGhost.ID, eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	assert.Equal(t, 1, resGhost.Updated)
	assert.Equal(t, 0, resGhost.Conflicts, "non-existent owner sub_id MUST be treated as unowned")
	adopted, err := repo.GetSource(ctx, ghostSrc.SourceID)
	require.NoError(t, err)
	require.NotNil(t, adopted)
	assert.Equal(t, subGhost.ID, adopted.SubID)
	assert.Equal(t, "Ghost Adopted", adopted.BookSourceName)
}

func TestRuleSubMigration00018ClearsETagAndPopulatesConflicts(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "pre00018.db")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// If 00018 failed to clear saved ETag, the server would return 304 and skip conflict recording!
		if r.Header.Get("If-None-Match") == `"subb-etag"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"subb-etag"`)
		_, _ = w.Write([]byte(`[
			{"bookSourceName":"Shared B","bookSourceUrl":"https://shared-pre18.example.com","bookSourceType":0,"enabled":true}
		]`))
	}))
	defer srv.Close()

	// 1. Create DB migrated only through v17 and seed existing subs with saved ETag/SHA + shared URL.
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)")
	require.NoError(t, err)
	prov, err := store.NewMigrationProvider(rawDB)
	require.NoError(t, err)
	_, err = prov.UpTo(ctx, 17)
	require.NoError(t, err)
	ver, err := prov.GetDBVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(17), ver)

	now := time.Now().Unix()
	_, err = rawDB.ExecContext(ctx, `
INSERT INTO legado_rule_subs (id, name, url, type, custom_order, auto_update, update_ts, update_interval, silent_update, js, show_rule, source_url, is_trusted, default_enabled, etag, body_sha256, updated_at)
VALUES
  ('sub_a', 'Sub A', ?, 0, 0, 0, ?, 24, 1, '', '', '', 0, 0, '"suba-etag"', 'sha_suba', ?),
  ('sub_b', 'Sub B', ?, 0, 0, 0, ?, 24, 1, '', '', '', 0, 0, '"subb-etag"', 'sha_subb', ?)`,
		srv.URL+"/suba.json", now, now, srv.URL+"/subb.json", now, now)
	require.NoError(t, err)

	sharedURL := "https://shared-pre18.example.com"
	sharedID := legado.SourceIDFromURL(sharedURL)
	_, err = rawDB.ExecContext(ctx, `
INSERT INTO legado_sources (source_id, book_source_url, book_source_name, book_source_type, enabled, enabled_explore, is_trusted, sub_id, raw_json, respond_time, last_update_time, updated_at)
VALUES (?, ?, 'Shared Pre18 A', 0, 0, 1, 0, 'sub_a', '{"bookSourceName":"Shared Pre18 A","bookSourceUrl":"https://shared-pre18.example.com","bookSourceType":0}', 180000, 0, ?)`,
		sharedID, sharedURL, now)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	// 2. Reopen via store.Open -> applies migration 00018 (backfills origin_sub_id & clears etag/body_sha256).
	st, err := store.Open(ctx, dbPath)
	require.NoError(t, err)
	defer st.Close()

	var etagAfter, shaAfter, originAfter string
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT etag, body_sha256 FROM legado_rule_subs WHERE id = 'sub_b'`).Scan(&etagAfter, &shaAfter))
	assert.Equal(t, "", etagAfter, "migration 00018 must clear saved etag")
	assert.Equal(t, "", shaAfter, "migration 00018 must clear saved body_sha256")
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT origin_sub_id FROM legado_sources WHERE source_id = ?`, sharedID).Scan(&originAfter))
	assert.Equal(t, "sub_a", originAfter)

	// 3. Refresh sub_b: must NOT skip with 304, must detect conflict and populate legado_rule_sub_conflicts!
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	repo := legado.NewRepo(st, []string{u.Host})
	eng := legado.NewEngine([]string{u.Host})
	eng.SetAllowLoopbackForTest(true)

	resB, err := repo.RefreshRuleSubConditional(ctx, "sub_b", eng.FetchRuleSubWithMeta)
	require.NoError(t, err)
	assert.False(t, resB.NotModified, "post-00018 refresh must NOT skip via 304")
	assert.Equal(t, 1, resB.Conflicts)

	var conflictCnt int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM legado_rule_sub_conflicts WHERE book_source_url = ? AND sub_id = 'sub_b'`, sharedURL).Scan(&conflictCnt))
	assert.Equal(t, 1, conflictCnt, "post-00018 refresh must backfill conflict table")

	// Deleting sub_a with cleanupSources=true now protects the backfilled shared URL!
	deletedA, err := repo.DeleteRuleSubWithOptions(ctx, "sub_a", true)
	require.NoError(t, err)
	assert.Equal(t, int64(0), deletedA)
	preserved, err := repo.GetSource(ctx, sharedID)
	require.NoError(t, err)
	require.NotNil(t, preserved)
}

func TestSourcesSummaryIndexesAndExplainQueryPlan(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "summary-idx.db"))
	require.NoError(t, err)
	defer st.Close()
	repo := legado.NewRepo(st, nil)

	for i := 0; i < 120; i++ {
		_, err := repo.UpsertSource(ctx, legado.BookSource{
			BookSourceURL:  fmt.Sprintf("https://idx-%03d.example.com", i),
			BookSourceName: fmt.Sprintf("IdxSource-%03d", i),
			BookSourceType: legado.SourceTypeText,
			Enabled:        i < 10,
			CustomOrder:    i % 7,
			SubID:          fmt.Sprintf("sub_%d", i%3),
		}, true)
		require.NoError(t, err)
	}
	_, err = st.W.ExecContext(ctx, `ANALYZE`)
	require.NoError(t, err)

	explainDetails := func(q string, args ...any) []string {
		rows, qerr := st.R.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		require.NoError(t, qerr)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
			out = append(out, detail)
		}
		require.NoError(t, rows.Err())
		return out
	}

	// Default summary sort must use idx_legado_sources_summary_order with zero TEMP B-TREE.
	mainPlan := strings.Join(explainDetails(`
SELECT source_id, book_source_url, book_source_name, book_source_group, book_source_type,
       custom_order, enabled, enabled_explore, is_trusted, sub_id, respond_time, has_login_ui
FROM legado_sources
ORDER BY enabled DESC, custom_order ASC, book_source_name ASC
LIMIT 80 OFFSET 0`), " | ")
	assert.Contains(t, mainPlan, "idx_legado_sources_summary_order")
	assert.NotContains(t, mainPlan, "TEMP B-TREE")

	// enabled=1 summary sort must also use idx_legado_sources_summary_order with zero TEMP B-TREE.
	enabledPlan := strings.Join(explainDetails(`
SELECT source_id, book_source_url, book_source_name, book_source_group, book_source_type,
       custom_order, enabled, enabled_explore, is_trusted, sub_id, respond_time, has_login_ui
FROM legado_sources
WHERE enabled = 1
ORDER BY enabled DESC, custom_order ASC, book_source_name ASC
LIMIT 80 OFFSET 0`), " | ")
	assert.Contains(t, enabledPlan, "idx_legado_sources_summary_order")
	assert.NotContains(t, enabledPlan, "TEMP B-TREE")

	// sub_id filter must seek idx_legado_sources_sub_enabled (no full table scan).
	subPlan := strings.Join(explainDetails(`
SELECT source_id, book_source_url, book_source_name, book_source_group, book_source_type,
       custom_order, enabled, enabled_explore, is_trusted, sub_id, respond_time, has_login_ui
FROM legado_sources
WHERE sub_id = ?
ORDER BY enabled DESC, custom_order ASC, book_source_name ASC
LIMIT 80 OFFSET 0`, "sub_1"), " | ")
	assert.Contains(t, subPlan, "idx_legado_sources_sub_enabled")
	assert.NotContains(t, subPlan, "SCAN legado_sources")

	// Cleanup query by origin_sub_id/sub_id/enabled must use idx_legado_sources_origin_sub.
	cleanupPlan := strings.Join(explainDetails(`
SELECT source_id, book_source_url
FROM legado_sources
WHERE sub_id = ? AND origin_sub_id = ? AND enabled = 0`, "sub_1", "sub_1"), " | ")
	assert.Contains(t, cleanupPlan, "idx_legado_sources_origin_sub")

	// Old redundant idx_legado_sources_order must be absent at v19.
	var oldIdx int
	require.NoError(t, st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_legado_sources_order'`).Scan(&oldIdx))
	assert.Equal(t, 0, oldIdx)
}

func TestSourcesSummaryHasLoginUiLifecycleAndMigrationBackfill(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "has-login-ui.db")
	st, err := store.Open(ctx, dbPath)
	require.NoError(t, err)
	repo := legado.NewRepo(st, nil)

	// 1) Import source with loginUi -> summary HasLoginUI=true & persisted column=1.
	srcURL := "https://login-lifecycle.example.com"
	saved, err := repo.UpsertSource(ctx, legado.BookSource{
		BookSourceURL:  srcURL,
		BookSourceName: "LoginSource",
		BookSourceType: legado.SourceTypeText,
		LoginUI:        `[{"name":"user","type":"text"}]`,
		Enabled:        true,
	}, false)
	require.NoError(t, err)

	page, err := repo.ListSourcesSummary(ctx, legado.SourceFilter{Query: "LoginSource"})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.True(t, page.Items[0].HasLoginUI)

	// 2) Update same source removing loginUi -> summary HasLoginUI=false.
	_, err = repo.UpsertSource(ctx, legado.BookSource{
		BookSourceURL:  srcURL,
		BookSourceName: "LoginSource",
		BookSourceType: legado.SourceTypeText,
		LoginUI:        "",
		Enabled:        true,
	}, false)
	require.NoError(t, err)

	page, err = repo.ListSourcesSummary(ctx, legado.SourceFilter{Query: "LoginSource"})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.False(t, page.Items[0].HasLoginUI)

	// 3) RuleSub refresh upsert keeps has_login_ui synchronized in both directions (mainJs loginUi hook -> removed).
	subURL := "https://example.com/login-sub.json"
	_, err = repo.UpsertRuleSub(ctx, legado.RuleSub{ID: "sub_login", Name: "LoginSub", URL: subURL})
	require.NoError(t, err)

	subURL2 := "https://sub-login.example.com"
	subPayload, merr := json.Marshal([]map[string]any{{
		"bookSourceUrl":  subURL2,
		"bookSourceName": "SubMainJSLogin",
		"bookSourceType": 0,
		"mainJs":         "function loginUi() { return '[]'; }",
	}})
	require.NoError(t, merr)
	_, err = repo.RefreshRuleSubConditional(ctx, "sub_login", func(context.Context, legado.RuleSub) (legado.RuleSubFetchResult, error) {
		return legado.RuleSubFetchResult{Raw: subPayload, ETag: "v1"}, nil
	})
	require.NoError(t, err)
	page, err = repo.ListSourcesSummary(ctx, legado.SourceFilter{Query: "SubMainJSLogin"})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.True(t, page.Items[0].HasLoginUI)

	// Next refresh removes loginUi hook while only changing mainJs -> diff clause triggers update & resets has_login_ui=0.
	subPayloadV2, merr := json.Marshal([]map[string]any{{
		"bookSourceUrl":  subURL2,
		"bookSourceName": "SubMainJSLogin",
		"bookSourceType": 0,
		"mainJs":         "function search() { return []; }",
	}})
	require.NoError(t, merr)
	resV2, err := repo.RefreshRuleSubConditional(ctx, "sub_login", func(context.Context, legado.RuleSub) (legado.RuleSubFetchResult, error) {
		return legado.RuleSubFetchResult{Raw: subPayloadV2, ETag: "v2"}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, resV2.Updated)
	page, err = repo.ListSourcesSummary(ctx, legado.SourceFilter{Query: "SubMainJSLogin"})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.False(t, page.Items[0].HasLoginUI)
	require.NoError(t, st.Close())

	// 4) DownTo(18) -> insert raw pre-00019 rows -> Up(19) verifies SQLite json_extract backfill!
	rawDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	prov, err := store.NewMigrationProvider(rawDB)
	require.NoError(t, err)
	_, err = prov.DownTo(ctx, 18)
	require.NoError(t, err)

	preID1 := saved.SourceID + "_pre1"
	preID2 := saved.SourceID + "_pre2"
	_, err = rawDB.ExecContext(ctx, `
INSERT INTO legado_sources (source_id, book_source_url, book_source_name, book_source_type, enabled, enabled_explore, is_trusted, sub_id, origin_sub_id, raw_json, respond_time, last_update_time, updated_at)
VALUES
  (?, 'https://pre1.example.com', 'PreLoginUI', 0, 1, 1, 0, '', '', '{"bookSourceUrl":"https://pre1.example.com","bookSourceName":"PreLoginUI","loginUi":"[]"}', 100, 0, 1),
  (?, 'https://pre2.example.com', 'PrePlain', 0, 1, 1, 0, '', '', '{"bookSourceUrl":"https://pre2.example.com","bookSourceName":"PrePlain"}', 100, 0, 1)`, preID1, preID2)
	require.NoError(t, err)

	_, err = prov.Up(ctx)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	st2, err := store.Open(ctx, dbPath)
	require.NoError(t, err)
	defer st2.Close()
	repo2 := legado.NewRepo(st2, nil)

	pPre1, err := repo2.ListSourcesSummary(ctx, legado.SourceFilter{Query: "PreLoginUI"})
	require.NoError(t, err)
	require.Len(t, pPre1.Items, 1)
	assert.True(t, pPre1.Items[0].HasLoginUI)

	pPre2, err := repo2.ListSourcesSummary(ctx, legado.SourceFilter{Query: "PrePlain"})
	require.NoError(t, err)
	require.Len(t, pPre2.Items, 1)
	assert.False(t, pPre2.Items[0].HasLoginUI)
}
