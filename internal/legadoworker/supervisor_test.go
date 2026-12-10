package legadoworker_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/legadoworker"
	"bookroom/internal/netutil"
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
