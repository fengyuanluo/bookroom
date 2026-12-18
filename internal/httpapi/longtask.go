package httpapi

import (
	"context"
	"fmt"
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

// limitAdmissions caches per-limit admission controllers so a Config-driven
// Server does not allocate a new counter on every request.
var limitAdmissions sync.Map // uint64(global)<<32 | uint64(perUser) -> *longTaskAdmission

// longTaskController returns the admission controller for this Server's config.
// A Config with explicit limits selects (or lazily builds) a controller keyed by
// the clamped pair; zero values fall back to the shared env-seeded controller.
func (s *Server) longTaskController() *longTaskAdmission {
	if s != nil && s.Cfg != nil {
		global := s.Cfg.LongTaskGlobalConcurrency
		perUser := s.Cfg.LongTaskPerUserConcurrency
		if global > 0 || perUser > 0 {
			if global <= 0 {
				global = defaultLongTaskGlobal
			}
			if perUser <= 0 {
				perUser = defaultLongTaskPerUser
			}
			if perUser > global {
				perUser = global
			}
			key := uint64(global)<<32 | uint64(perUser)
			if sharedLongTasks.globalCap == global && sharedLongTasks.perUser == perUser {
				return sharedLongTasks
			}
			v, ok := limitAdmissions.Load(key)
			if !ok {
				v, _ = limitAdmissions.LoadOrStore(key, newLongTaskAdmission(global, perUser))
			}
			return v.(*longTaskAdmission)
		}
	}
	return sharedLongTasks
}

// acquireLongTaskFor is the handler-side entry that honors Server.Cfg limits.
func (s *Server) acquireLongTask(ctx context.Context, userID string, weight int) (func(), error) {
	return s.longTaskController().Acquire(ctx, userID, weight)
}

// legadoCheckBudget returns the configured source-check total budget, falling
// back to the env/default when the Server has no Config or a zero value.
func (s *Server) legadoCheckBudget() time.Duration {
	if s != nil && s.Cfg != nil && s.Cfg.LegadoCheckTotalBudget > 0 {
		return s.Cfg.LegadoCheckTotalBudget
	}
	return legadoCheckTotalBudget()
}

// --- duplicate-work deduplication (F-07/F-41) ---

// dedupCall is one in-flight execution shared by duplicate requests.
type dedupCall struct {
	done     chan struct{}
	val      any
	err      error
	active   int // leader + followers still attached; guarded by dedupGroup.mu
	finished bool
	cancel   context.CancelFunc // guarded by dedupGroup.mu
}

type dedupGroup struct {
	mu    sync.Mutex
	calls map[string]*dedupCall
}

var sharedDedup = &dedupGroup{calls: map[string]*dedupCall{}}

// dropWaiter decrements the active waiter count and cancels the shared work when
// the last waiter (leader or follower) has gone and fn has not returned yet.
func (g *dedupGroup) dropWaiter(c *dedupCall) {
	g.mu.Lock()
	if c.active > 0 {
		c.active--
	}
	if c.active == 0 && !c.finished {
		c.cancel()
	}
	g.mu.Unlock()
}

// run executes fn once per key among concurrent callers. The leader runs
// with a context detached from its own request cancellation (bounded by
// timeout) so a leader disconnect cannot poison followers (F-41); a
// follower whose ctx ends simply stops waiting. onWait, if set, is invoked
// for followers so SSE handlers can report that they joined an in-flight job.
// The shared leader context is cancelled as soon as the last active waiter
// (leader or follower) is gone, so an abandoned job never holds worker slots
// for its full timeout budget.
func (g *dedupGroup) run(ctx context.Context, key string, timeout time.Duration, onWait func(), fn func(context.Context) (any, error)) (any, bool, error) {
	g.mu.Lock()
	if c, ok := g.calls[key]; ok {
		c.active++
		g.mu.Unlock()
		defer g.dropWaiter(c)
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
	leaderCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	c := &dedupCall{done: make(chan struct{}), cancel: cancel, active: 1} // leader counts as a waiter
	g.calls[key] = c
	g.mu.Unlock()
	// A leader disconnect drops the leader's own waiter slot; if followers remain, the
	// shared work keeps running for them, otherwise it is cancelled promptly.
	stopWatch := context.AfterFunc(ctx, func() { g.dropWaiter(c) })
	var val any
	var err error
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("longtask panic: %v", rec)
			}
		}()
		val, err = fn(leaderCtx)
	}()
	if stopWatch() {
		// AfterFunc was prevented from running; drop the leader's slot now.
		g.dropWaiter(c)
	}
	cancel()
	c.val, c.err = val, err
	g.mu.Lock()
	c.finished = true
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
