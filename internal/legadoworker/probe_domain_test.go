package legadoworker_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProbeDomainHeadFallbackGetRangeAndSSRF(t *testing.T) {
	var (
		headOKCalls  atomic.Int32
		head405Calls atomic.Int32
		getFallback  atomic.Int32
		rangeSeen    atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/head-ok":
			headOKCalls.Add(1)
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/head-405":
			if r.Method == http.MethodHead {
				head405Calls.Add(1)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			getFallback.Add(1)
			if r.Header.Get("Range") == "bytes=0-0" {
				rangeSeen.Store(true)
			}
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("x"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	sup := newTestSupervisor(t, []string{u.Host}, 256)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := sup.ProbeDomain(ctx, srv.URL+"/head-ok", true)
	require.NoError(t, err)
	require.True(t, res.Reachable)
	require.Equal(t, http.StatusNoContent, res.Status)
	require.EqualValues(t, 1, headOKCalls.Load())

	res, err = sup.ProbeDomain(ctx, srv.URL+"/head-405", true)
	require.NoError(t, err)
	require.True(t, res.Reachable)
	require.Equal(t, http.StatusPartialContent, res.Status)
	require.EqualValues(t, 1, head405Calls.Load())
	require.EqualValues(t, 1, getFallback.Load())
	require.True(t, rangeSeen.Load(), "GET fallback must request Range: bytes=0-0")

	// Untrusted probe against a loopback trusted host must be SSRF-blocked without dialing.
	before := headOKCalls.Load()
	res, err = sup.ProbeDomain(ctx, srv.URL+"/head-ok", false)
	require.NoError(t, err)
	require.False(t, res.Reachable)
	require.Equal(t, "blocked", res.ErrorCode)
	require.Equal(t, before, headOKCalls.Load())
}
