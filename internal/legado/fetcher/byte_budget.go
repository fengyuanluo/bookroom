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
// is read, sized by the response Content-Length when known (or a small
// initial probe otherwise) and reconciled to the actual body size before
// decode. Waiters queue FIFO and respect ctx cancellation; small requests
// may bypass a large waiter when capacity allows so a single 64 MiB RuleSub
// wait does not block ordinary 10 MiB/smaller fetches.
const globalBodyBudgetBytes = 64 << 20

// smallBodyReservation is the threshold below which a request may bypass a
// queue waiting on a larger reservation if the budget currently fits it.
const smallBodyReservation = 1 << 20

// initialUnknownBodyReservation is the opening reservation for responses with
// no Content-Length (chunked transfer): modest, then resized as bytes arrive.
const initialUnknownBodyReservation = 64 << 10

// maxSmallBypassesPerWaiter bounds how many small reservations may jump ahead
// of the head waiter so continuous small traffic can never starve large waiters (S6-11).
const maxSmallBypassesPerWaiter = 4

type byteBudget struct {
	mu      sync.Mutex
	limit   int64
	used    int64
	waiters []*byteWaiter
}

type byteWaiter struct {
	n        int64
	bypasses int
	ready    chan struct{}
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
	canBypass := len(b.waiters) > 0 &&
		n <= smallBodyReservation &&
		n < b.limit/2 &&
		b.waiters[0].bypasses < maxSmallBypassesPerWaiter
	if b.used+n <= b.limit && (len(b.waiters) == 0 || canBypass) {
		if canBypass {
			b.waiters[0].bypasses++
		}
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
				b.grantWaitersLocked()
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
	b.grantWaitersLocked()
}

func (b *byteBudget) grantWaitersLocked() {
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

// KnownBodyReservationSize returns the reservation size to request before
// reading a response body: min(bodyLimit, ContentLength) when the server
// provided a non-negative length, or a modest initial reservation when unknown
// (chunked transfer). This avoids reserving a full 10 MiB for every tiny fetch.
func KnownBodyReservationSize(bodyLimit, contentLength int64) int64 {
	if bodyLimit <= 0 {
		return 0
	}
	if contentLength >= 0 {
		if contentLength < bodyLimit {
			return contentLength
		}
		return bodyLimit
	}
	if initialUnknownBodyReservation > bodyLimit {
		return bodyLimit
	}
	return initialUnknownBodyReservation
}

// reservation is a mutable handle for an acquired body-budget reservation
// that can be resized as Content-Length or actual bytes become known.
type reservation struct {
	b      *byteBudget
	n      int64
	active bool
}

// AcquireReservation acquires the initial reservation n and returns a handle
// that can be resized before the caller's defer Release runs.
func (b *byteBudget) AcquireReservation(ctx context.Context, n int64) (*reservation, error) {
	if n > b.limit {
		n = b.limit
	}
	if _, err := b.acquire(ctx, n); err != nil {
		return nil, err
	}
	return &reservation{b: b, n: n, active: true}, nil
}

// Resize adjusts the outstanding reservation to newN. It waits on ctx if
// growing requires queuing for other reservations.
func (r *reservation) Resize(ctx context.Context, newN int64) error {
	if r == nil || !r.active || r.b == nil {
		return nil
	}
	if newN < 0 {
		newN = 0
	}
	if newN > r.b.limit {
		newN = r.b.limit
	}
	if newN == r.n {
		return nil
	}
	if newN < r.n {
		delta := r.n - newN
		r.b.mu.Lock()
		r.b.used -= delta
		if r.b.used < 0 {
			r.b.used = 0
		}
		r.n = newN
		r.b.grantWaitersLocked()
		r.b.mu.Unlock()
		return nil
	}
	delta := newN - r.n
	r.b.mu.Lock()
	if r.b.used+delta <= r.b.limit {
		r.b.used += delta
		r.n = newN
		r.b.mu.Unlock()
		return nil
	}
	r.b.mu.Unlock()
	// Cannot grow in place: release this reservation and acquire the larger
	// one through the normal waiter path so the global budget is never exceeded.
	oldN := r.n
	r.active = false
	r.b.release(oldN)
	if _, err := r.b.acquire(ctx, newN); err != nil {
		return err
	}
	r.n = newN
	r.active = true
	return nil
}

// Release frees the reservation. Safe to call multiple times.
func (r *reservation) Release() {
	if r == nil || !r.active || r.b == nil {
		return
	}
	r.active = false
	r.b.release(r.n)
}
