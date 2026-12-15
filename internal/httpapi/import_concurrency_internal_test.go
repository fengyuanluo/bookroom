package httpapi

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"bookroom/internal/legado"
	"bookroom/internal/legadoworker"
	"bookroom/internal/netutil"
)

// The handler-level clamp is independent of the env clamp: Deps values are normalized here so
// an out-of-range operator setting can never spawn an unbounded goroutine pool.
func TestImportConcurrencyResolution(t *testing.T) {
	cases := []struct{ in, want int }{
		{0, 16},
		{-5, 1},
		{1, 1},
		{4, 4},
		{16, 16},
		{24, 24},
		{64, 64},
		{65, 64},
		{1000, 64},
	}
	for _, tc := range cases {
		s := &Server{Deps: Deps{DiscoverImportConcurrency: tc.in}}
		assert.Equal(t, tc.want, s.importConcurrency(), "DiscoverImportConcurrency=%d", tc.in)
	}
}

// Default chapter retry delays are 400ms then 1200ms plus jitter, and Deps can replace them.
func TestDiscoverChapterRetryDelay(t *testing.T) {
	s := &Server{}
	for attempt, base := range []time.Duration{400 * time.Millisecond, 1200 * time.Millisecond} {
		for range 20 {
			got := s.chapterRetryDelay(attempt)
			assert.GreaterOrEqual(t, got, base, "attempt %d", attempt)
			assert.LessOrEqual(t, got, base+base/4, "attempt %d", attempt)
		}
	}
	s.DiscoverImportRetryBackoff = func(int) time.Duration { return 7 * time.Millisecond }
	assert.Equal(t, 7*time.Millisecond, s.chapterRetryDelay(0))
}

// Only transient upstream blips may be replayed; client/policy errors must fail fast.
func TestTransientChapterErrorClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"upstream_502", &legado.UpstreamProblem{Status: 502, Code: "upstream_error"}, true},
		{"rate_limited", &legado.UpstreamProblem{Status: 429, Code: "rate_limited"}, true},
		{"timeout", &legado.UpstreamProblem{Status: 504, Code: "timeout"}, true},
		{"bare_503", &legado.UpstreamProblem{Status: 503}, true},
		{"not_found", &legado.UpstreamProblem{Status: 404, Code: "not_found"}, false},
		{"auth_required", &legado.UpstreamProblem{Status: 401, Code: "auth_required"}, false},
		{"forbidden", &legado.UpstreamProblem{Status: 403, Code: "forbidden"}, false},
		{"bad_request", &legado.UpstreamProblem{Status: 400, Code: "bad_request"}, false},
		{"unsupported_capability", &legado.UpstreamProblem{Status: 422, Code: "unsupported_browser_capability"}, false},
		{"ssrf_code", &legado.UpstreamProblem{Status: 403, Code: "ssrf_blocked"}, false},
		{"ssrf_wrapped", fmt.Errorf("%w: denied", netutil.ErrBlocked), false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, true},
		{"worker_crash", fmt.Errorf("%w: pipe", legadoworker.ErrWorkerCrashed), true},
		{"transport", errors.New("read tcp: connection reset by peer"), true},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, transientChapterError(tc.err))
		})
	}
}
