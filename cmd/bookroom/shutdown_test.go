package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// F-19: first signal cancels gracefully, second force-exits.
func TestSignalContextSecondSignalForcesExit(t *testing.T) {
	ch := make(chan os.Signal, 2)
	forced := make(chan struct{}, 1)
	ctx, stop := signalContextFrom(ch, func() { forced <- struct{}{} })
	defer stop()
	ch <- os.Interrupt
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("first signal did not cancel ctx")
	}
	ch <- os.Interrupt
	select {
	case <-forced:
	case <-time.After(time.Second):
		t.Fatal("second signal did not force exit")
	}
}

func serveTestServer(t *testing.T, handler http.HandlerFunc) (*http.Server, context.CancelFunc, string) {
	t.Helper()
	serveCtx, serveCancel := context.WithCancel(context.Background())
	hs := &http.Server{
		Handler:     handler,
		BaseContext: func(net.Listener) context.Context { return serveCtx },
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = hs.Serve(ln) }()
	return hs, serveCancel, "http://" + ln.Addr().String()
}

// F-19: a long task that respects ctx is aborted after the grace period
// instead of holding shutdown for its full budget.
func TestShutdownHTTPServerAbortsLongTask(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	hs, serveCancel, base := serveTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	})
	go func() {
		resp, err := http.Get(base + "/")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	start := time.Now()
	forced, err := shutdownHTTPServer(hs, serveCancel, 100*time.Millisecond, 3*time.Second)
	require.NoError(t, err)
	require.False(t, forced)
	require.Less(t, time.Since(start), 2*time.Second)
}

// F-19: a handler ignoring ctx is force-closed at the total deadline.
func TestShutdownHTTPServerForceClosesStuckHandler(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	hs, serveCancel, base := serveTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
	})
	defer close(release)
	go func() {
		resp, err := http.Get(base + "/")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	start := time.Now()
	forced, err := shutdownHTTPServer(hs, serveCancel, 100*time.Millisecond, 500*time.Millisecond)
	require.NoError(t, err)
	require.True(t, forced)
	require.Less(t, time.Since(start), 2*time.Second)
}

// F-19: background wait is bounded.
func TestWaitGroupTimeout(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	require.False(t, waitGroupTimeout(&wg, 50*time.Millisecond))
	wg.Done()
	require.True(t, waitGroupTimeout(&wg, time.Second))
}
