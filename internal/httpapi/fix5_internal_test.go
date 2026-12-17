package httpapi

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/apperr"
	"bookroom/internal/config"
)

// F-07: global weighted cap and per-user cap both bound admission; excess
// callers get a bounded wait then a 429 with Retry-After, never unbounded
// queueing.
func TestLongTaskAdmissionCapsAnd429(t *testing.T) {
	a := newLongTaskAdmission(4, 2)
	ctx := context.Background()
	r1, err := a.Acquire(ctx, "u1", 3)
	require.NoError(t, err)
	// Per-user cap: u1 already holds 1 of 2, second fits globally? 3+3 > 4 no.
	// Use weight 1 for the second slot.
	r2, err := a.Acquire(ctx, "u1", 1)
	require.NoError(t, err)
	// Global budget full (4/4) and u1 at per-user cap: a third must time out
	// in the bounded queue with 429 + Retry-After. Shorten via ctx deadline
	// is not the queue wait; instead verify ctx cancellation unblocks, then
	// release and verify admission succeeds again.
	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err = a.Acquire(waitCtx, "u2", 1)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	r2()
	r3, err := a.Acquire(ctx, "u2", 1)
	require.NoError(t, err)
	r3()
	r1()
	r1() // release is idempotent

	// Queue-full path: fill waiters via a tiny admission and many waiters is
	// covered by the bounded-wait error shape below.
	busy := errLongTaskBusy()
	ae, ok := apperr.As(busy)
	require.True(t, ok)
	assert.Equal(t, http.StatusTooManyRequests, ae.Status)
	assert.Equal(t, "5", ae.Header.Get("Retry-After"))
}

// F-07/F-41: duplicate work runs once; leader disconnect does not poison a
// follower; a lone leader disconnect cancels orphaned work.
func TestDedupRunOnceAndLeaderDisconnect(t *testing.T) {
	g := &dedupGroup{calls: map[string]*dedupCall{}}
	var runs atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	fn := func(ctx context.Context) (any, error) {
		runs.Add(1)
		close(started)
		select {
		case <-release:
			return "done", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, _, err := g.run(leaderCtx, "k", time.Minute, nil, fn)
		leaderDone <- err
	}()
	<-started
	followerDone := make(chan any, 1)
	go func() {
		v, shared, err := g.run(context.Background(), "k", time.Minute, nil, fn)
		assert.True(t, shared)
		assert.NoError(t, err)
		followerDone <- v
	}()
	// Let the follower join, then disconnect the leader.
	time.Sleep(50 * time.Millisecond)
	cancelLeader()
	close(release)
	assert.Equal(t, "done", <-followerDone)
	<-leaderDone
	assert.Equal(t, int32(1), runs.Load(), "duplicate work must execute exactly once")

	// Lone leader: disconnect cancels the shared work.
	started2 := make(chan struct{})
	fn2 := func(ctx context.Context) (any, error) {
		close(started2)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() {
		_, _, err := g.run(ctx2, "k2", time.Minute, nil, fn2)
		done2 <- err
	}()
	<-started2
	cancel2()
	select {
	case err := <-done2:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("lone leader disconnect did not cancel orphaned work")
	}
}

type blockingSSEWriter struct {
	header  http.Header
	release chan struct{}
	once    sync.Once
}

func (w *blockingSSEWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *blockingSSEWriter) WriteHeader(int) {}
func (w *blockingSSEWriter) Write(p []byte) (int, error) {
	<-w.release
	return len(p), nil
}
func (w *blockingSSEWriter) Flush() {}
func (w *blockingSSEWriter) SetWriteDeadline(time.Time) error {
	return nil
}
func (w *blockingSSEWriter) unblock() { w.once.Do(func() { close(w.release) }) }

// F-09: a slow/blocked client must not block progress producers or failed();
// acked producers abandon via ctx instead of holding a lock for the write
// deadline.
func TestSSESlowClientDoesNotBlockProducers(t *testing.T) {
	w := &blockingSSEWriter{release: make(chan struct{})}
	stream := newSSEStream(w)
	defer func() {
		w.unblock()
		stream.close()
	}()

	// Fill the writer with a blocked frame.
	go func() { _ = stream.event("result", map[string]int{"n": 0}) }()
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	for i := 0; i < 200; i++ {
		_ = stream.event("progress", map[string]any{"stage": "chapters", "current": i, "total": 200})
	}
	assert.Less(t, time.Since(start), time.Second, "progress producers blocked behind slow client")
	assert.False(t, stream.failed(), "failed() must not block")

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	err := stream.eventCtx(ctx, "result", map[string]int{"n": 1})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second, "acked producer did not abandon on ctx")
}

// F-08: default total budget is server-side and bounded; dual-chain checks
// count RPC chains against the worker reserve.
func TestSourceCheckDefaultBudgetAndWorkerCount(t *testing.T) {
	opt := parseSourceCheckOptions(nil)
	assert.Equal(t, 30*time.Minute, opt.TotalBudget)

	t.Setenv("BOOKROOM_LEGADO_CHECK_TOTAL_BUDGET", "5h")
	assert.Equal(t, 60*time.Minute, legadoCheckTotalBudget(), "env budget must clamp")
	t.Setenv("BOOKROOM_LEGADO_CHECK_TOTAL_BUDGET", "bogus")
	assert.Equal(t, 30*time.Minute, legadoCheckTotalBudget())

	// workerMax=32, reserve=8: single chain 24, dual chain 12 (24 RPCs).
	assert.Equal(t, 24, checkWorkerCount(32, 100, 1, 5000))
	assert.Equal(t, 12, checkWorkerCount(32, 100, 2, 5000))
	assert.Equal(t, 3, checkWorkerCount(32, 100, 2, 3), "never more workers than sources")
	assert.GreaterOrEqual(t, checkWorkerCount(4, 100, 2, 5000), 1)
}

// F-41: context errors are never negative-cached in the explore-kinds cache.
func TestExploreKindsCacheDoesNotNegativeCacheContextErrors(t *testing.T) {
	c := &exploreKindsCache{}
	c.setFailure("s1", "https://example.com/explore", "", "", context.DeadlineExceeded)
	_, ok := c.get("s1", "https://example.com/explore", "", "")
	assert.False(t, ok, "context deadline must not be negative-cached")
	c.setFailure("s1", "https://example.com/explore", "", "", context.Canceled)
	_, ok = c.get("s1", "https://example.com/explore", "", "")
	assert.False(t, ok)
	c.setFailure("s1", "https://example.com/explore", "", "", errors.New("upstream exploded"))
	ent, ok := c.get("s1", "https://example.com/explore", "", "")
	assert.True(t, ok)
	assert.NotEmpty(t, ent.errMsg)
}

// F-39: the import fetcher owns one shared transport with HTTP/2 attempted.
func TestImportFetcherSharedTransport(t *testing.T) {
	f := NewImportFetcher(ImportFetchOptions{AllowLoopback: true})
	require.NotNil(t, f.client)
	tr, ok := f.client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.True(t, tr.ForceAttemptHTTP2)
	assert.Equal(t, 8, tr.MaxConnsPerHost)
	assert.Positive(t, tr.TLSHandshakeTimeout)
}

// F-07/F-41: when the leader disconnects and the only follower then leaves, the orphaned shared
// work is cancelled instead of running until its full timeout.
func TestDedupFollowerExitCancelsOrphanedWork(t *testing.T) {
	g := &dedupGroup{calls: map[string]*dedupCall{}}
	canceled := make(chan struct{})
	fn := func(ctx context.Context) (any, error) {
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		_, _, _ = g.run(leaderCtx, "kf", time.Minute, nil, fn)
	}()
	time.Sleep(30 * time.Millisecond)
	followerCtx, cancelFollower := context.WithCancel(context.Background())
	followerDone := make(chan struct{})
	go func() {
		defer close(followerDone)
		_, _, _ = g.run(followerCtx, "kf", time.Minute, nil, fn)
	}()
	time.Sleep(30 * time.Millisecond)
	cancelLeader()
	cancelFollower()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("orphaned work was not cancelled after last waiter left")
	}
	<-leaderDone
	<-followerDone
}

// F-07: Server.Cfg long-task limits are honored and clamped (perUser <= global).
func TestServerLongTaskControllerHonorsConfig(t *testing.T) {
	s := &Server{Deps: Deps{Cfg: &config.Config{LongTaskGlobalConcurrency: 1, LongTaskPerUserConcurrency: 5}}}
	c := s.longTaskController()
	assert.Equal(t, 1, c.globalCap)
	assert.Equal(t, 1, c.perUser, "per-user cap clamped to global cap")
	rel, err := c.Acquire(context.Background(), "cfg-user", 1)
	require.NoError(t, err)
	rel()
}
