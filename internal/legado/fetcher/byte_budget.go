package fetcher

import (
	"context"
	"sync"
)

// globalBodyBudget bounds the total response-body bytes being read/decoded
// across ALL HTTPFetcher instances in the process (F-04). Previously each
// request had only a per-request cap (10 MiB, RuleSub 64 MiB), so 32
// concurrent fetches could hold 320 MiB+ of bodies (times decode copies)
// and trip the worker RSS watchdog, killing every in-flight RPC.
//
// Reservation happens after response headers arrive and before the body
// is read, sized by the request's body limit, and is released after
// decoding. Waiters queue FIFO and respect ctx cancellation; there is no
// unbounded goroutine pile-up beyond the callers already waiting.
const globalBodyBudgetBytes = 64 << 20

type byteBudget struct {
	mu      sync.Mutex
	limit   int64
	used    int64
	waiters []*byteWaiter
}

type byteWaiter struct {
	n     int64
	ready chan struct{}
}

var sharedBodyBudget = newByteBudget(globalBodyBudgetBytes)

func newByteBudget(limit int64) *byteBudget {
	return &byteBudget{limit: limit}
}

func (b *byteBudget) acquire(ctx context.Context, n int64) (func(), error) {
	if n <= 0 {
		return func() {}, nil
	}
	if n > b.limit {
		n = b.limit
	}
	b.mu.Lock()
	if len(b.waiters) == 0 && b.used+n <= b.limit {
		b.used += n
		b.mu.Unlock()
		return b.releaser(n), nil
	}
	w := &byteWaiter{n: n, ready: make(chan struct{})}
	b.waiters = append(b.waiters, w)
	b.mu.Unlock()

	select {
	case <-w.ready:
		return b.releaser(n), nil
	case <-ctx.Done():
		b.mu.Lock()
		for i, other := range b.waiters {
			if other == w {
				b.waiters = append(b.waiters[:i], b.waiters[i+1:]...)
				b.mu.Unlock()
				return nil, ctx.Err()
			}
		}
		b.mu.Unlock()
		// Already granted concurrently with cancellation: hand the
		// reservation back through the normal release path.
		b.release(n)
		return nil, ctx.Err()
	}
}

func (b *byteBudget) releaser(n int64) func() {
	var once sync.Once
	return func() { once.Do(func() { b.release(n) }) }
}

func (b *byteBudget) release(n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= n
	if b.used < 0 {
		b.used = 0
	}
	// Grant waiters FIFO while they fit.
	for len(b.waiters) > 0 {
		head := b.waiters[0]
		if b.used+head.n > b.limit {
			break
		}
		b.waiters = b.waiters[1:]
		b.used += head.n
		close(head.ready)
	}
}

// Used reports currently reserved bytes (tests/diagnostics).
func (b *byteBudget) Used() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}
