package httpapi

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"bookroom/internal/apperr"
)

// Long-task admission (F-07). One process-wide controller bounds the weighted
// number of concurrent discover search / import / source-check / serial jobs
// and the number of such jobs a single user may hold at once. The limits use
// the foundation-contract environment names; group 3 lands them in
// internal/config, at which point these reads can be replaced by cfg fields
// without changing call sites. Until then the values are read (and clamped)
// here so the bound is effective in this patch alone.
//
// Weights reflect fan-out: a search fans out to <=16 worker RPCs, an import
// to <=64 chapter fetches plus packaging, a source check to two RPC chains
// per source. With the default global budget of 8 that admits e.g. two
// imports and one search, or four searches, but never an unbounded pile-up
// behind the legado-worker pool.
const (
	longTaskWeightSearch = 2
	longTaskWeightImport = 3
	longTaskWeightCheck  = 4
	longTaskWeightSerial = 2

	defaultLongTaskGlobal  = 8
	defaultLongTaskPerUser = 2
	maxLongTaskGlobal      = 64
	maxLongTaskPerUser     = 16
	// Bounded queue: at most this many callers may wait for a slot, and each
	// waits at most longTaskQueueWait before receiving 429. No unbounded
	// queueing (foundation contract section 3).
	maxLongTaskWaiters = 32
	longTaskQueueWait  = 3 * time.Second
)

func longTaskLimitFromEnv(name string, def, maxV int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	if n > maxV {
		return maxV
	}
	return n
}

type longTaskAdmission struct {
	mu        sync.Mutex
	changed   chan struct{} // closed (and replaced) on every release
	globalCap int
	perUser   int
	used      int
	byUser    map[string]int
	waiters   int
}

func newLongTaskAdmission(globalCap, perUser int) *longTaskAdmission {
	if globalCap <= 0 {
		globalCap = defaultLongTaskGlobal
	}
	if perUser <= 0 {
		perUser = defaultLongTaskPerUser
	}
	return &longTaskAdmission{
		changed:   make(chan struct{}),
		globalCap: globalCap,
		perUser:   perUser,
		byUser:    map[string]int{},
	}
}

var sharedLongTasks = newLongTaskAdmission(
	longTaskLimitFromEnv("BOOKROOM_LONG_TASK_GLOBAL_CONCURRENCY", defaultLongTaskGlobal, maxLongTaskGlobal),
	longTaskLimitFromEnv("BOOKROOM_LONG_TASK_PER_USER_CONCURRENCY", defaultLongTaskPerUser, maxLongTaskPerUser),
)

func errLongTaskBusy() error {
	ae := apperr.New(http.StatusTooManyRequests, "too-many-long-tasks",
		"too many long-running tasks in progress; retry shortly")
	ae.Header = http.Header{"Retry-After": {"5"}}
	return ae
}

// Acquire takes weight units of the global budget and one per-user slot.
// It waits at most longTaskQueueWait (respecting ctx) in a bounded queue;
// beyond that it fails fast with a 429 apperr instead of queueing unboundedly.
func (a *longTaskAdmission) Acquire(ctx context.Context, userID string, weight int) (func(), error) {
	if weight <= 0 {
		weight = 1
	}
	if weight > a.globalCap {
		weight = a.globalCap
	}
	deadline := time.Now().Add(longTaskQueueWait)
	a.mu.Lock()
	queued := false
	for {
		if a.used+weight <= a.globalCap && a.byUser[userID] < a.perUser {
			if queued {
				a.waiters--
			}
			a.used += weight
			a.byUser[userID]++
			a.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					a.mu.Lock()
					a.used -= weight
					if a.byUser[userID] <= 1 {
						delete(a.byUser, userID)
					} else {
						a.byUser[userID]--
					}
					close(a.changed)
					a.changed = make(chan struct{})
					a.mu.Unlock()
				})
			}, nil
		}
		if !queued {
			if a.waiters >= maxLongTaskWaiters {
				a.mu.Unlock()
				return nil, errLongTaskBusy()
			}
			a.waiters++
			queued = true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			a.waiters--
			a.mu.Unlock()
			return nil, errLongTaskBusy()
		}
		changed := a.changed
		a.mu.Unlock()
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			a.mu.Lock()
			a.waiters--
			a.mu.Unlock()
			return nil, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
		a.mu.Lock()
	}
}

// acquireLongTask is the handler entry point using the shared controller.
func acquireLongTask(ctx context.Context, userID string, weight int) (func(), error) {
	return sharedLongTasks.Acquire(ctx, userID, weight)
}

// --- duplicate-work deduplication (F-07/F-41) ---

// dedupCall is one in-flight execution shared by duplicate requests.
type dedupCall struct {
	done    chan struct{}
	val     any
	err     error
	waiters int // guarded by dedupGroup.mu
}

type dedupGroup struct {
	mu    sync.Mutex
	calls map[string]*dedupCall
}

var sharedDedup = &dedupGroup{calls: map[string]*dedupCall{}}

// run executes fn once per key among concurrent callers. The leader runs
// with a context detached from its own request cancellation (bounded by
// timeout) so a leader disconnect cannot poison followers (F-41); a
// follower whose ctx ends simply stops waiting. onWait, if set, is invoked
// for followers so SSE handlers can report that they joined an in-flight job.
func (g *dedupGroup) run(ctx context.Context, key string, timeout time.Duration, onWait func(), fn func(context.Context) (any, error)) (any, bool, error) {
	g.mu.Lock()
	if c, ok := g.calls[key]; ok {
		c.waiters++
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			c.waiters--
			g.mu.Unlock()
		}()
		if onWait != nil {
			onWait()
		}
		select {
		case <-c.done:
			return c.val, true, c.err
		case <-ctx.Done():
			return nil, true, ctx.Err()
		}
	}
	c := &dedupCall{done: make(chan struct{})}
	g.calls[key] = c
	g.mu.Unlock()

	leaderCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	// Cancel the shared work only when the leader leaves AND no follower is
	// still waiting for its result; a lone leader disconnect still stops
	// orphaned work promptly.
	stopWatch := context.AfterFunc(ctx, func() {
		g.mu.Lock()
		orphaned := c.waiters == 0
		g.mu.Unlock()
		if orphaned {
			cancel()
		}
	})
	val, err := fn(leaderCtx)
	stopWatch()
	cancel()
	c.val, c.err = val, err
	g.mu.Lock()
	if g.calls[key] == c {
		delete(g.calls, key)
	}
	g.mu.Unlock()
	close(c.done)
	if ctx.Err() != nil && err == nil {
		// Leader disconnected while work finished for followers; still
		// report the result to this caller only if it is still listening.
		select {
		case <-ctx.Done():
			return val, false, ctx.Err()
		default:
		}
	}
	return val, false, err
}

func runDeduped(ctx context.Context, key string, timeout time.Duration, onWait func(), fn func(context.Context) (any, error)) (any, bool, error) {
	return sharedDedup.run(ctx, key, timeout, onWait, fn)
}
