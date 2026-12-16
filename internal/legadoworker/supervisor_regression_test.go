package legadoworker_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bookroom/internal/legado"
	"bookroom/internal/legadoworker"
)

// F-01: 32 concurrent RPCs sharing one *BookSource whose state delta is
// non-empty every time must not race on Cookies/Variables (run with -race).
func TestWorkerSharedSourceConcurrentNoRace(t *testing.T) {
	sup := newTestSupervisor(t, nil, 256)
	src := &legado.BookSource{
		SourceID: "shared", BookSourceURL: "https://shared.example.com", BookSourceName: "Shared", Enabled: true,
		Cookies:   map[string]string{"shared.example.com": "a=1"},
		Variables: map[string]string{"k": "v"},
		MainJS:    `function search(key,page){ source.setVariable("v"+Math.random()); return [{name:"x",bookUrl:"https://shared.example.com/b"}]; }`,
	}
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := sup.Search(context.Background(), src, "q", 1)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.NotEmpty(t, src.Variables)
}

// F-30: an oversize request frame is rejected in the parent with
// ErrRequestTooLarge; the worker (same PID) and siblings survive.
func TestWorkerOversizeRequestRejectedWorkerSurvives(t *testing.T) {
	ctx := context.Background()
	sup := newTestSupervisor(t, nil, 256)
	pid1, err := sup.Ping(ctx)
	require.NoError(t, err)

	_, _, err = sup.EvalJS(ctx, strings.Repeat("x", 25<<20))
	require.ErrorIs(t, err, legadoworker.ErrRequestTooLarge)

	bigSrc := &legado.BookSource{
		SourceID: "big", BookSourceURL: "https://big.example.com", BookSourceName: "Big", Enabled: true,
		JSLib: strings.Repeat("y", 25<<20),
	}
	_, err = sup.Search(ctx, bigSrc, "q", 1)
	require.ErrorIs(t, err, legadoworker.ErrRequestTooLarge)

	pid2, err := sup.Ping(ctx)
	require.NoError(t, err)
	require.Equal(t, pid1, pid2, "oversize request must not kill the worker")
	out, _, err := sup.EvalJS(ctx, `"still-ok"`)
	require.NoError(t, err)
	require.Equal(t, "still-ok", out)
}

// F-27: the worker process environment contains no parent secrets.
func TestWorkerEnvDoesNotLeakSecrets(t *testing.T) {
	t.Setenv("BOOKROOM_JWT_SECRET", "jwt-secret-value-0123456789abcdef")
	t.Setenv("BOOKROOM_ADMIN_PASSWORD", "admin-password-value")
	sup := newTestSupervisor(t, nil, 256)
	pid, err := sup.Ping(context.Background())
	require.NoError(t, err)
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		t.Skipf("/proc environ unavailable: %v", err)
	}
	env := string(raw)
	require.NotContains(t, env, "BOOKROOM_JWT_SECRET")
	require.NotContains(t, env, "jwt-secret-value")
	require.NotContains(t, env, "BOOKROOM_ADMIN_PASSWORD")
	require.Contains(t, env, "BOOKROOM_LEGADO_MEM_LIMIT_MIB=")
}

// F-19: Close prevents respawn; later calls fail with ErrWorkerClosed.
func TestSupervisorClosePreventsRespawn(t *testing.T) {
	sup := newTestSupervisor(t, nil, 256)
	_, err := sup.Ping(context.Background())
	require.NoError(t, err)
	sup.Close()
	sup.Close() // idempotent
	_, err = sup.Ping(context.Background())
	require.ErrorIs(t, err, legadoworker.ErrWorkerClosed)
}

// F-06: under saturation, excess callers get the ErrWorkerBusy sentinel
// (mapped for upstream backoff) while ping still answers via the priority lane.
func TestWorkerBusySentinelAndPingPriority(t *testing.T) {
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
			return
		}
		_, _ = fmt.Fprint(w, `{"items":[]}`)
	}))
	defer slowSrv.Close()
	u, err := url.Parse(slowSrv.URL)
	require.NoError(t, err)
	sup := legadoworker.NewSupervisor(legadoworker.Options{
		Args:           []string{"-test.run=^TestWorkerHelperProcess$"},
		ExtraEnv:       []string{"BOOKROOM_TEST_WORKER=1"},
		TrustedHosts:   []string{u.Host},
		MemLimitMiB:    96,
		HardRSSMiB:     256,
		MaxConcurrency: 16, // admission 48 + 48 waiters
		PollInterval:   20 * time.Millisecond,
	})
	t.Cleanup(sup.Close)
	src := &legado.BookSource{
		SourceID: "slow", BookSourceURL: slowSrv.URL, BookSourceName: "Slow", Enabled: true, IsTrusted: true,
		SearchURL:  slowSrv.URL + "/s?key={{key}}",
		RuleSearch: &legado.SearchRule{BookList: "$.items[*]", Name: "$.name", BookURL: "$.bookUrl"},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const callers = 140
	errs := make(chan error, callers)
	for range callers {
		go func() {
			_, err := sup.Search(ctx, src, "q", 1)
			errs <- err
		}()
	}
	// Let admission fill, then ping must still answer promptly.
	time.Sleep(700 * time.Millisecond)
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer pingCancel()
	_, err = sup.Ping(pingCtx)
	require.NoError(t, err, "ping must use the priority lane under saturation")

	cancel()
	busy := 0
	for range callers {
		if err := <-errs; err != nil && strings.Contains(err.Error(), legadoworker.ErrWorkerBusy.Error()) {
			busy++
		}
	}
	require.Positive(t, busy, "saturated admission must surface ErrWorkerBusy")
}
