package script

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// ErrMemoryBudget is returned when an execution attempts to exceed the shared
// process-level MemoryBudget. It is combined with ErrScriptFailed so callers
// that classify script errors see a script failure while budget tests can match
// the sentinel directly.
var ErrMemoryBudget = errors.New("memory_budget_exceeded")

// MemoryBudget tracks concurrently charged Go/native allocations across one
// Engine (and therefore across all Goja VM executions and Go bindings).
// Charges are fail-fast: exceeding the limit returns an error instead of
// letting the worker climb toward the container's 512 MiB SIGKILL threshold.
type MemoryBudget struct {
	mu    sync.Mutex
	used  int64
	limit int64
}

// NewMemoryBudget creates a budget with an optional byte limit (<=0 means unlimited).
func NewMemoryBudget(limit int64) *MemoryBudget {
	if limit < 0 {
		limit = 0
	}
	return &MemoryBudget{limit: limit}
}

// Limit returns the configured byte limit (0 when unlimited).
func (b *MemoryBudget) Limit() int64 {
	if b == nil {
		return 0
	}
	return b.limit
}

// Used returns the currently charged bytes.
func (b *MemoryBudget) Used() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Remaining returns uncharged bytes, or -1 when unlimited.
func (b *MemoryBudget) Remaining() int64 {
	if b == nil || b.limit <= 0 {
		return -1
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if rem := b.limit - b.used; rem > 0 {
		return rem
	}
	return 0
}

// Acquire reserves n bytes, returning ErrScriptFailed+ErrMemoryBudget when the
// limit would be exceeded. The reservation must be released with Release.
func (b *MemoryBudget) Acquire(n int64) error {
	if b == nil || n <= 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit > 0 && b.used+n > b.limit {
		return fmt.Errorf("%w: %w: used %d + requested %d exceeds limit %d bytes",
			ErrScriptFailed, ErrMemoryBudget, b.used, n, b.limit)
	}
	b.used += n
	return nil
}

// Release returns n previously acquired bytes to the budget.
func (b *MemoryBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= n
	if b.used < 0 {
		b.used = 0
	}
}

type memoryBudgetContextKey struct{}

// WithMemoryBudget attaches b to ctx for nested helpers (TTF/fetch/parse).
func WithMemoryBudget(ctx context.Context, b *MemoryBudget) context.Context {
	if b == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, memoryBudgetContextKey{}, b)
}

func memoryBudgetFromContext(ctx context.Context) *MemoryBudget {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(memoryBudgetContextKey{}).(*MemoryBudget)
	return b
}

func acquireContextBudget(ctx context.Context, n int64) error {
	if n <= 0 {
		return nil
	}
	return memoryBudgetFromContext(ctx).Acquire(n)
}

func releaseContextBudget(ctx context.Context, n int64) {
	if n <= 0 {
		return
	}
	memoryBudgetFromContext(ctx).Release(n)
}
