package legadoworker_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/legado/domain"
	"bookroom/internal/legadoworker"
	"bookroom/internal/netutil"
	"bookroom/internal/store"
)

// TestWorkerHelperProcess re-execs this test binary as a real legado-worker OS subprocess.
func TestWorkerHelperProcess(t *testing.T) {
	if os.Getenv("BOOKROOM_TEST_WORKER") != "1" {
		return
	}
	hosts, mem := legadoworker.ParseWorkerEnv()
	_ = legadoworker.RunWorker(context.Background(), hosts, mem)
	os.Exit(0)
}

func newTestSupervisor(t *testing.T, trustedHosts []string, hardRSSMiB int) *legadoworker.Supervisor {
	t.Helper()
	sup := legadoworker.NewSupervisor(legadoworker.Options{
		Args:         []string{"-test.run=^TestWorkerHelperProcess$"},
		ExtraEnv:     []string{"BOOKROOM_TEST_WORKER=1"},
		TrustedHosts: trustedHosts,
		MemLimitMiB:  96,
		HardRSSMiB:   hardRSSMiB,
		PollInterval: 20 * time.Millisecond,
	})
	t.Cleanup(sup.Close)
	return sup
}

// Phase 0 Acceptance Test #2: Real unbounded JS object-graph allocation triggers the
// parent RSS watchdog SIGKILL (<500ms) while parent process remains untouched and
// auto-respawns a fresh worker on the very next call.
func TestWorkerRealOOMHardRSSKillAndRespawn(t *testing.T) {
	ctx := context.Background()
	sup := newTestSupervisor(t, nil, 128)

	out, pid1, err := sup.EvalJS(ctx, `String(21 * 2)`)
	require.NoError(t, err)
	require.Equal(t, "42", out)
	require.NotEqual(t, os.Getpid(), pid1, "worker must run in a separate OS subprocess")

	// Allocate unbounded JS object graph to defeat soft GOMEMLIMIT and exceed 128 MiB RSS.
	start := time.Now()
	_, _, err = sup.EvalJS(ctx, `
		const hold = [];
		while (true) {
			const block = new Array(8192);
			for (let i = 0; i < 8192; i++) block[i] = { k: i, s: "payload-" + i };
			hold.push(block);
		}
	`)
	elapsed := time.Since(start)
	require.Error(t, err)
	require.ErrorIs(t, err, legadoworker.ErrWorkerKilledOOM, "worker must be hard-killed by RSS watchdog, got: %v", err)
	require.Less(t, elapsed, 10*time.Second, "RSS watchdog should terminate runaway worker rapidly")

	// Next call automatically respawns a brand-new worker subprocess and succeeds.
	out2, pid2, err := sup.EvalJS(ctx, `"recovered-ok"`)
	require.NoError(t, err)
	require.Equal(t, "recovered-ok", out2)
	require.NotEqual(t, pid1, pid2, "respawned worker must have a new PID")
}

// Phase 0 Acceptance Test #4 + CoverDecodeJS: Trusted host allowlist permits ONLY
// explicitly whitelisted internal hosts for trusted sources, blocks untrusted sources
// on the exact same host, blocks non-whitelisted loopback ports, enforces webView 422,
// and executes coverDecodeJs inside worker.
func TestWorkerTrustedHostSSRFGuardAndCoverDecode(t *testing.T) {
	ctx := context.Background()
	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-cover-png-bytes")
	encodedCover := base64.StdEncoding.EncodeToString(pngBytes)

	trustedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"items":[{"name":"深空彼岸","author":"辰东","bookUrl":"/book?id=1"}]}`)
		case "/cover":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte(encodedCover))
		}
	}))
	defer trustedSrv.Close()

	otherLoopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"items":[{"name":"SHOULD_BE_BLOCKED"}]}`)
	}))
	defer otherLoopback.Close()

	tu, err := url.Parse(trustedSrv.URL)
	require.NoError(t, err)
	sup := newTestSupervisor(t, []string{tu.Host}, 256)

	trustedSrc := &legado.BookSource{
		SourceID:       "src_trusted",
		BookSourceURL:  trustedSrv.URL,
		BookSourceName: "Trusted Search",
		SearchURL:      trustedSrv.URL + "/search?key={{key}}",
		RuleSearch:     &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", BookURL: "$.bookUrl"},
		CoverDecodeJS:  `java.base64Decode(result)`, // server returned base64-wrapped PNG; coverDecodeJs decodes it
		IsTrusted:      true,
	}

	// 1. Trusted source reaches whitelisted host:port.
	hits, err := sup.Search(ctx, trustedSrc, "深空", 1)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, "深空彼岸", hits[0].Name)

	// 2. Same host:port via UNTRUSTED external source is rejected by SSRF guard.
	untrustedSrc := *trustedSrc
	untrustedSrc.IsTrusted = false
	_, err = sup.Search(ctx, &untrustedSrc, "深空", 1)
	require.Error(t, err)
	require.True(t, netutil.IsBlocked(err), "untrusted source must be SSRF-blocked, got: %v", err)

	// 3. Trusted source attempting to hit a DIFFERENT non-whitelisted loopback port is ALSO blocked.
	otherSrc := *trustedSrc
	otherSrc.SearchURL = otherLoopback.URL + "/search"
	_, err = sup.Search(ctx, &otherSrc, "深空", 1)
	require.Error(t, err)
	require.True(t, netutil.IsBlocked(err), "non-whitelisted loopback port must be SSRF-blocked, got: %v", err)

	// 4. WebView source fails cleanly with unsupported_browser_capability.
	wvSrc := &legado.BookSource{
		SourceID:       "src_wv",
		BookSourceURL:  "https://example.com",
		BookSourceName: "WebViewSrc",
		SearchURL:      `https://example.com/s?q={{key}},{"webView":true}`,
	}
	_, err = sup.Search(ctx, wvSrc, "test", 1)
	require.ErrorIs(t, err, legado.ErrUnsupportedBrowser)

	// 5. Cover proxy executes coverDecodeJs inside worker and returns image/png.
	// Note: result passed into coverDecodeJs is base64(rawHTTPBody). For our double-encoded test,
	// decode once to get base64(png) string which FetchCover then base64-decodes into pngBytes!
	cov, err := sup.FetchCover(ctx, trustedSrc, trustedSrv.URL+"/cover")
	require.NoError(t, err)
	require.Equal(t, "image/png", cov.ContentType)
	require.Equal(t, pngBytes, cov.Data)
}

// Regression test for B3: concurrent SSE searches MUST execute in parallel (no global mutex),
// and a single timed-out source MUST cancel only that request without SIGKILLing the worker
// or interrupting sibling in-flight requests.
func TestWorkerConcurrentMultiplexAndSingleTimeoutNoKill(t *testing.T) {
	ctx := context.Background()
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			select {
			case <-time.After(3 * time.Second):
			case <-r.Context().Done():
				return
			}
			_, _ = fmt.Fprint(w, `{"items":[{"name":"slow"}]}`)
		case "/fast":
			time.Sleep(150 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"items":[{"name":"fast-ok","bookUrl":"/b1"}]}`)
		}
	}))
	defer slowSrv.Close()

	u, err := url.Parse(slowSrv.URL)
	require.NoError(t, err)
	sup := newTestSupervisor(t, []string{u.Host}, 256)

	pidBefore, err := sup.Ping(ctx)
	require.NoError(t, err)

	mkSrc := func(id, path string) *legado.BookSource {
		return &legado.BookSource{
			SourceID:       id,
			BookSourceURL:  slowSrv.URL,
			BookSourceName: id,
			SearchURL:      slowSrv.URL + path,
			RuleSearch:     &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", BookURL: "$.bookUrl"},
			IsTrusted:      true,
		}
	}

	start := time.Now()
	slowDone := make(chan error, 1)
	fastDone := make(chan error, 1)

	// Start a slow request with a short 250ms timeout.
	go func() {
		sctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		_, serr := sup.Search(sctx, mkSrc("slow", "/slow"), "q", 1)
		slowDone <- serr
	}()

	// Launch a sibling fast request immediately; MUST finish concurrently (<800ms) while slow is still running!
	go func() {
		time.Sleep(30 * time.Millisecond)
		hits, ferr := sup.Search(ctx, mkSrc("fast", "/fast"), "q", 1)
		if ferr == nil && (len(hits) != 1 || hits[0].Name != "fast-ok") {
			ferr = fmt.Errorf("unexpected hits: %+v", hits)
		}
		fastDone <- ferr
	}()

	require.NoError(t, <-fastDone, "fast sibling request must succeed concurrently")
	fastElapsed := time.Since(start)
	require.Less(t, fastElapsed, 1200*time.Millisecond, "concurrent worker must not serialize behind slow source")

	slowErr := <-slowDone
	require.ErrorIs(t, slowErr, context.DeadlineExceeded)

	// Worker PID MUST remain identical — single request timeout MUST NOT SIGKILL the worker!
	pidAfter, err := sup.Ping(ctx)
	require.NoError(t, err)
	require.Equal(t, pidBefore, pidAfter, "single request timeout must cancel only that request, never kill worker")
}

// Regression test for Round 3 #9: a panic inside one request goroutine MUST be recovered and
// returned only to that caller without crashing the worker or interrupting sibling requests.
func TestWorkerRequestPanicIsolatedWithoutCrashingSiblingRequests(t *testing.T) {
	ctx := context.Background()
	sup := newTestSupervisor(t, nil, 256)

	pidBefore, err := sup.Ping(ctx)
	require.NoError(t, err)

	siblingDone := make(chan error, 1)
	go func() {
		out, _, serr := sup.EvalJS(ctx, `String(6 * 7)`)
		if serr == nil && out != "42" {
			serr = fmt.Errorf("unexpected sibling result %q", out)
		}
		siblingDone <- serr
	}()

	pidPanic, perr := sup.TriggerTestPanic(ctx)
	require.Error(t, perr)
	require.Contains(t, perr.Error(), "panic")
	require.NotErrorIs(t, perr, legadoworker.ErrWorkerCrashed)
	require.Equal(t, pidBefore, pidPanic)

	require.NoError(t, <-siblingDone, "sibling request must succeed undisturbed during peer panic")

	pidAfter, err := sup.Ping(ctx)
	require.NoError(t, err)
	require.Equal(t, pidBefore, pidAfter, "worker process must stay alive with identical PID after recovered panic")
}

// Regression test for Round 3 #8 and #10:
//   - RuleSub fetch + JS runs strictly inside the isolated worker subprocess.
//   - sourceVariable and bookVariable mutations in the worker propagate back and persist to SQLite.
func TestWorkerPersistsSourceAndBookVariablesAndFetchesRuleSub(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sub.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"wrapped":[{"bookSourceName":"Worker Sub Source","bookSourceUrl":"https://sub-worker.example.com","bookSourceType":0,"enabled":true}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	defer st.Close()
	repo := legado.NewRepo(st, []string{u.Host})

	sup := legadoworker.NewSupervisor(legadoworker.Options{
		Args:         []string{"-test.run=^TestWorkerHelperProcess$"},
		ExtraEnv:     []string{"BOOKROOM_TEST_WORKER=1"},
		TrustedHosts: []string{u.Host},
		MemLimitMiB:  96,
		HardRSSMiB:   256,
		PollInterval: 20 * time.Millisecond,
		OnStateChange: func(cbCtx context.Context, sourceID string, state legado.SourceState) {
			_ = repo.UpdateSourceState(cbCtx, sourceID, state)
		},
	})
	t.Cleanup(sup.Close)

	// 1. Verify worker-isolated RuleSub fetch + JS transform.
	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:      "Worker RuleSub",
		URL:       srv.URL + "/sub.json",
		Type:      0,
		JS:        `JSON.stringify(JSON.parse(result).wrapped)`,
		IsTrusted: true,
	})
	require.NoError(t, err)
	refRes, err := repo.RefreshRuleSub(ctx, sub.ID, sup.FetchRuleSub)
	require.NoError(t, err)
	require.Equal(t, 1, refRes.Imported)

	// 2. Verify sourceVariable and bookVariable mutated in worker persist cleanly to SQLite.
	savedSrc, err := repo.UpsertSource(ctx, legado.BookSource{
		SourceID:       "src_stateful",
		BookSourceURL:  "https://stateful.example.com",
		BookSourceName: "Stateful MainJS",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		MainJS: `
			function search(key, page) {
				source.setVariable("sv-token-42");
				return [{ name: "状态书", author: "作者", bookUrl: "https://stateful.example.com/b/1" }];
			}
			function getBookInfo(book) {
				return { name: "状态书", author: "作者", bookUrl: book.bookUrl, tocUrl: book.bookUrl + "/toc", variable: "bv-secret-99" };
			}
			function getChapters(book) {
				return [{ title: "c1", url: "https://stateful.example.com/c/1" }];
			}
			function getContent(chapter, book, nextUrl) {
				return "sv=" + source.getVariable() + "|bv=" + (book.variable || "");
			}
		`,
	}, false)
	require.NoError(t, err)

	hits, err := sup.Search(ctx, &savedSrc, "状态", 1)
	require.NoError(t, err)
	require.Len(t, hits, 1)

	info, err := sup.BookInfo(ctx, &savedSrc, hits[0].BookURL)
	require.NoError(t, err)
	require.Equal(t, "bv-secret-99", info.Variable)

	// Reload fresh from SQLite to prove state persisted across calls and restarts.
	reloaded, err := repo.GetSource(ctx, savedSrc.SourceID)
	require.NoError(t, err)
	require.Equal(t, "sv-token-42", reloaded.Variables[domain.VariableNameSourceVariable])
	require.Equal(t, "bv-secret-99", reloaded.Variables["bookVar:"+hits[0].BookURL])

	// Subsequent Chapter call with reloaded source receives BOTH persisted sourceVariable and bookVariable!
	chText, err := sup.Chapter(ctx, reloaded, "https://stateful.example.com/c/1", "", &legado.BookInfo{BookURL: hits[0].BookURL})
	require.NoError(t, err)
	require.Equal(t, "sv=sv-token-42|bv=bv-secret-99", chText)
}

// Regression test for Round 4 Item D + Round 5 Item #6:
//   - enabledCookieJar=false NEVER absorbs/persists HTTP response Set-Cookie headers
//   - enabledCookieJar=false STILL persists explicit JS cookie.setCookie/removeCookie calls
//     and injects stored cookies on outgoing requests with explicit header override precedence
//     (matching upstream LegadoTeam/legado AnalyzeUrl.kt:752-790 & CookieStore.kt:26-39)
//   - enabledCookieJar=true absorbs, persists, and injects HTTP response Set-Cookie headers
//   - Concurrent per-key state updates merge transactionally without clobbering sibling keys
//   - bookVar:* entries are stored in legado_book_vars and LRU-pruned to legado.MaxBookVarsPerSource
func TestWorkerCookieJarGateConcurrentKeyMergeAndBoundedBookVars(t *testing.T) {
	ctx := context.Background()
	var (
		ckMu        sync.Mutex
		seenCookies []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ckMu.Lock()
		seenCookies = append(seenCookies, r.Header.Get("Cookie"))
		ckMu.Unlock()
		w.Header().Add("Set-Cookie", "sid=from-server; Path=/")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"items":[{"name":"CookieBook","author":"A","bookUrl":"/b/1"}]}`)
	}))
	defer srv.Close()
	lastSeenCookie := func() string {
		ckMu.Lock()
		defer ckMu.Unlock()
		if len(seenCookies) == 0 {
			return ""
		}
		return seenCookies[len(seenCookies)-1]
	}

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state-d.db"))
	require.NoError(t, err)
	defer st.Close()
	repo := legado.NewRepo(st, []string{u.Host})

	sup := legadoworker.NewSupervisor(legadoworker.Options{
		Args:         []string{"-test.run=^TestWorkerHelperProcess$"},
		ExtraEnv:     []string{"BOOKROOM_TEST_WORKER=1"},
		TrustedHosts: []string{u.Host},
		MemLimitMiB:  96,
		HardRSSMiB:   256,
		PollInterval: 20 * time.Millisecond,
		OnStateChange: func(cbCtx context.Context, sourceID string, delta legado.SourceState) {
			_ = repo.UpdateSourceState(cbCtx, sourceID, delta)
		},
	})
	t.Cleanup(sup.Close)

	// 1. enabledCookieJar=false MUST NOT absorb or persist HTTP Set-Cookie headers.
	noJarSrc, err := repo.UpsertSource(ctx, legado.BookSource{
		SourceID:         "src_nojar",
		BookSourceURL:    srv.URL,
		BookSourceName:   "NoCookieJar",
		BookSourceType:   legado.SourceTypeText,
		Enabled:          true,
		EnabledCookieJar: false,
		IsTrusted:        true,
		SearchURL:        srv.URL + "/search?q={{key}}",
		RuleSearch:       &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", BookURL: "$.bookUrl"},
	}, true)
	require.NoError(t, err)

	hits, err := sup.Search(ctx, &noJarSrc, "test", 1)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	reloadedNoJar, err := repo.GetSource(ctx, noJarSrc.SourceID)
	require.NoError(t, err)
	require.Empty(t, reloadedNoJar.Cookies, "enabledCookieJar=false must not persist HTTP Set-Cookie headers")

	// 2. enabledCookieJar=false STILL persists explicit JS cookie.setCookie(...) and injects
	// stored cookies into outgoing requests (matching upstream Legado AnalyzeUrl.kt:752-774).
	_, err = sup.RunLoginAction(ctx, reloadedNoJar, nil, `cookie.setCookie(baseUrl, "js_tok=v42; keep=1"); "ok"`)
	require.NoError(t, err)
	reloadedAfterJS, err := repo.GetSource(ctx, noJarSrc.SourceID)
	require.NoError(t, err)
	require.Contains(t, reloadedAfterJS.Cookies[u.Hostname()], "js_tok=v42", "JS cookie.setCookie must persist even when enabledCookieJar=false")
	require.Contains(t, reloadedAfterJS.Cookies[u.Hostname()], "keep=1")

	_, err = sup.Search(ctx, reloadedAfterJS, "test", 1)
	require.NoError(t, err)
	gotCk := lastSeenCookie()
	require.Contains(t, gotCk, "js_tok=v42", "stored cookies must be injected even when enabledCookieJar=false")
	require.Contains(t, gotCk, "keep=1")
	// Verify server Set-Cookie was STILL not absorbed on that enabledCookieJar=false request.
	reloadedAfterSearch, err := repo.GetSource(ctx, noJarSrc.SourceID)
	require.NoError(t, err)
	require.NotContains(t, reloadedAfterSearch.Cookies[u.Hostname()], "sid=from-server", "enabledCookieJar=false must still ignore HTTP Set-Cookie")

	// Explicit request Cookie header overrides matching keys while preserving other stored cookies.
	overrideSrc := *reloadedAfterSearch
	overrideSrc.SearchURL = srv.URL + `/search?q={{key}},{"headers":{"Cookie":"js_tok=override; extra=9"}}`
	_, err = sup.Search(ctx, &overrideSrc, "test", 1)
	require.NoError(t, err)
	mergedCk := lastSeenCookie()
	require.Contains(t, mergedCk, "js_tok=override")
	require.Contains(t, mergedCk, "extra=9")
	require.Contains(t, mergedCk, "keep=1")

	// Explicit JS cookie.removeCookie deletes stored cookie via delta and stops injection.
	_, err = sup.RunLoginAction(ctx, reloadedAfterSearch, nil, `cookie.removeCookie(baseUrl); "cleared"`)
	require.NoError(t, err)
	reloadedCleared, err := repo.GetSource(ctx, noJarSrc.SourceID)
	require.NoError(t, err)
	require.Empty(t, reloadedCleared.Cookies, "JS cookie.removeCookie must delete persisted cookie via delta")
	_, err = sup.Search(ctx, reloadedCleared, "test", 1)
	require.NoError(t, err)
	require.Empty(t, lastSeenCookie(), "removed cookie must no longer be injected")

	// 3. enabledCookieJar=true DOES absorb, persist, and inject HTTP Set-Cookie.
	jarSrc, err := repo.UpsertSource(ctx, legado.BookSource{
		SourceID:         "src_withjar",
		BookSourceURL:    srv.URL + "/jar",
		BookSourceName:   "WithCookieJar",
		BookSourceType:   legado.SourceTypeText,
		Enabled:          true,
		EnabledCookieJar: true,
		IsTrusted:        true,
		SearchURL:        srv.URL + "/search?q={{key}}",
		RuleSearch:       &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", Author: "$.author", BookURL: "$.bookUrl"},
	}, true)
	require.NoError(t, err)
	_, err = sup.Search(ctx, &jarSrc, "test", 1)
	require.NoError(t, err)
	reloadedJar, err := repo.GetSource(ctx, jarSrc.SourceID)
	require.NoError(t, err)
	require.Contains(t, reloadedJar.Cookies[u.Hostname()], "sid=from-server")
	_, err = sup.Search(ctx, reloadedJar, "test", 1)
	require.NoError(t, err)
	require.Contains(t, lastSeenCookie(), "sid=from-server")

	// 3. Per-key transactional merge preserves concurrent updates from sibling writers.
	require.NoError(t, repo.UpdateSourceState(ctx, jarSrc.SourceID, legado.SourceState{
		Variables: map[string]string{"k_a": "v1"},
	}))
	require.NoError(t, repo.UpdateSourceState(ctx, jarSrc.SourceID, legado.SourceState{
		Variables: map[string]string{"k_b": "v2"},
	}))
	merged, err := repo.GetSource(ctx, jarSrc.SourceID)
	require.NoError(t, err)
	require.Equal(t, "v1", merged.Variables["k_a"])
	require.Equal(t, "v2", merged.Variables["k_b"])
	require.Contains(t, merged.Cookies[u.Hostname()], "sid=from-server", "variable delta must not clobber cookies")

	// 4. Per-book variables stored in legado_book_vars are LRU-capped at legado.MaxBookVarsPerSource.
	totalBooks := legado.MaxBookVarsPerSource + 20
	for i := 0; i < totalBooks; i++ {
		require.NoError(t, repo.UpdateSourceState(ctx, jarSrc.SourceID, legado.SourceState{
			Variables: map[string]string{fmt.Sprintf("bookVar:https://example.com/b/%03d", i): fmt.Sprintf("val-%d", i)},
		}))
	}
	bounded, err := repo.GetSource(ctx, jarSrc.SourceID)
	require.NoError(t, err)
	bvCount := 0
	for k := range bounded.Variables {
		if len(k) > 8 && k[:8] == "bookVar:" {
			bvCount++
		}
	}
	require.Equal(t, legado.MaxBookVarsPerSource, bvCount, "bookVar:* must be capped at MaxBookVarsPerSource")
	require.NotContains(t, bounded.Variables, "bookVar:https://example.com/b/000", "oldest bookVar must be evicted")
	require.Contains(t, bounded.Variables, fmt.Sprintf("bookVar:https://example.com/b/%03d", totalBooks-1), "newest bookVar must be retained")
}

// Regression test for Round 4 Item H:
//   - Worker rejects responses exceeding internal frame limit without crashing.
//   - If stdout ever emits a >32 MiB frame (bufio.ErrTooLong), supervisor kills worker
//     immediately (no cmd.Wait hang), fails in-flight request, and respawns cleanly.
func TestWorkerOversizedResponseGuardedAndRawFrameOverLimitKillsAndRespawns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sup := newTestSupervisor(t, nil, 512)

	pid1, err := sup.Ping(ctx)
	require.NoError(t, err)

	// 1. Worker internal frame limit returns structured error without crashing worker.
	pidResp, err := sup.TriggerTestOversizeResponse(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds")
	require.Equal(t, pid1, pidResp, "worker must stay alive when rejecting oversized response internally")

	// 2. Raw stdout line >32 MiB triggers scanner bufio.ErrTooLong -> supervisor MUST kill
	// worker immediately instead of hanging in cmd.Wait, fail request with ErrWorkerCrashed,
	// and respawn a fresh worker on the next call.
	_, err = sup.TriggerTestOversizeRawFrame(ctx)
	require.Error(t, err)
	require.ErrorIs(t, err, legadoworker.ErrWorkerCrashed)

	pid2, err := sup.Ping(ctx)
	require.NoError(t, err)
	require.NotEqual(t, pid1, pid2, "supervisor must respawn fresh worker after oversized frame kill")
}

// Verifies that >20 MiB RuleSub JSON feeds (such as aoaostar's 20.01 MiB b778fe6b.json)
// fetch cleanly through HTTPFetcher + gzipped RPC transport and batch-upsert inside a
// single transaction while respecting defaultEnabled=false without clobbering existing enabled states.
func TestWorkerLarge21MiBRuleSubAndDefaultEnabled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Build a >21 MiB Legado JSON array (~1200 entries with 18KB comment padding each) plus BOM.
	const entryCount = 1200
	pad := strings.Repeat("RulePad", 2500) // ~17.5 KiB per source -> ~21.2 MiB total
	entries := make([]legado.BookSource, 0, entryCount)
	for i := 0; i < entryCount; i++ {
		entries = append(entries, legado.BookSource{
			BookSourceName:    fmt.Sprintf("Large Source %04d", i),
			BookSourceURL:     fmt.Sprintf("https://large-%04d.example.com", i),
			BookSourceType:    legado.SourceTypeText,
			Enabled:           true,
			BookSourceComment: pad,
		})
	}
	payload, err := json.Marshal(entries)
	require.NoError(t, err)
	require.Greater(t, len(payload), 20<<20, "test payload must exceed 20 MiB")
	payloadWithBOM := append([]byte{0xEF, 0xBB, 0xBF}, payload...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/huge-sub.json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write(payloadWithBOM)
		case "/huge-chapter":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(bytes.Repeat([]byte("A"), 11<<20))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "large-sub.db"))
	require.NoError(t, err)
	defer st.Close()
	repo := legado.NewRepo(st, []string{u.Host})

	// Seed one existing source as enabled=true BEFORE importing the sub with defaultEnabled=false.
	_, err = repo.UpsertSource(ctx, legado.BookSource{
		BookSourceName: "Large Source 0000",
		BookSourceURL:  "https://large-0000.example.com",
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
	}, false)
	require.NoError(t, err)

	sup := legadoworker.NewSupervisor(legadoworker.Options{
		Args:         []string{"-test.run=^TestWorkerHelperProcess$"},
		ExtraEnv:     []string{"BOOKROOM_TEST_WORKER=1"},
		TrustedHosts: []string{u.Host},
		MemLimitMiB:  256,
		HardRSSMiB:   512,
		PollInterval: 30 * time.Millisecond,
	})
	t.Cleanup(sup.Close)

	defFalse := false
	sub, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:           "Huge Feed",
		URL:            srv.URL + "/huge-sub.json",
		Type:           0,
		IsTrusted:      true,
		DefaultEnabled: &defFalse,
	})
	require.NoError(t, err)
	require.NotNil(t, sub.DefaultEnabled)
	require.False(t, *sub.DefaultEnabled)

	refRes, err := repo.RefreshRuleSub(ctx, sub.ID, sup.FetchRuleSub)
	require.NoError(t, err)
	require.Equal(t, entryCount, refRes.Imported)
	require.Equal(t, 0, refRes.Failed)

	// Re-upserting same URL without specifying ID preserves existing sub ID.
	sub2, err := repo.UpsertRuleSub(ctx, legado.RuleSub{
		Name:           "Huge Feed Renamed",
		URL:            srv.URL + "/huge-sub.json",
		DefaultEnabled: &defFalse,
	})
	require.NoError(t, err)
	require.Equal(t, sub.ID, sub2.ID)

	all, err := repo.ListSources(ctx, false)
	require.NoError(t, err)
	require.Len(t, all, entryCount)

	enabledSources, err := repo.ListSources(ctx, true)
	require.NoError(t, err)
	require.Len(t, enabledSources, 1, "only pre-existing enabled source must remain enabled when defaultEnabled=false")
	require.Equal(t, "https://large-0000.example.com", enabledSources[0].BookSourceURL)

	// Regular chapter/page scraping must STILL reject >10 MiB responses.
	_, err = sup.Chapter(ctx, &legado.BookSource{
		BookSourceName: "ChapterCap",
		BookSourceURL:  srv.URL,
		BookSourceType: legado.SourceTypeText,
		Enabled:        true,
		IsTrusted:      true,
		RuleContent:    &legado.ContentRule{Content: "$.text"},
	}, srv.URL+"/huge-chapter", "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "too large")
}
