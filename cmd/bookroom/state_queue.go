package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"bookroom/internal/legado"
)

// sourceStateQueue coalesces per-source cookie/variable deltas emitted by worker RPCs and
// flushes them asynchronously so worker replies never block on SQLite writes. Close waits
// for a final drain so graceful shutdown does not lose state.
type sourceStateQueue struct {
	repo *legado.Repo
	log  *slog.Logger

	mu      sync.Mutex
	pending map[string]legado.SourceState
	closed  bool
	notify  chan struct{}
	stop    chan struct{}
	done    chan struct{}
}

func newSourceStateQueue(repo *legado.Repo, log *slog.Logger) *sourceStateQueue {
	q := &sourceStateQueue{
		repo: repo, log: log, pending: make(map[string]legado.SourceState),
		notify: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
	}
	go q.run()
	return q
}

func (q *sourceStateQueue) Enqueue(_ context.Context, sourceID string, delta legado.SourceState) {
	if sourceID == "" {
		return
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.pending[sourceID] = mergeSourceState(q.pending[sourceID], delta)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *sourceStateQueue) run() {
	defer close(q.done)
	for {
		select {
		case <-q.stop:
			q.flush(q.drain())
			return
		case <-q.notify:
			q.flush(q.drain())
		}
	}
}

func (q *sourceStateQueue) drain() map[string]legado.SourceState {
	q.mu.Lock()
	batch := q.pending
	q.pending = make(map[string]legado.SourceState)
	q.mu.Unlock()
	return batch
}

func (q *sourceStateQueue) flush(batch map[string]legado.SourceState) {
	// One bounded budget for the whole batch so Close cannot wait
	// 5s per pending source during shutdown (F-19).
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for sourceID, delta := range batch {
		err := q.repo.UpdateSourceState(ctx, sourceID, delta)
		if err != nil && q.log != nil {
			q.log.Warn("persist legado source state failed", "sourceId", sourceID, "err", err)
		}
	}
}

func (q *sourceStateQueue) Close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	q.mu.Unlock()
	close(q.stop)
	select {
	case <-q.done:
	case <-time.After(20 * time.Second):
		if q.log != nil {
			q.log.Warn("source state queue did not drain within 20s; continuing shutdown")
		}
	}
}

// mergeSourceState composes two deltas in arrival order using UpdateSourceState's
// delete-then-set semantics while keeping the merged delta itself unambiguous.
func mergeSourceState(a, b legado.SourceState) legado.SourceState {
	out := legado.SourceState{}
	if len(a.Cookies) > 0 || len(a.DeletedCookies) > 0 {
		out.Cookies = make(map[string]string, len(a.Cookies))
		for k, v := range a.Cookies {
			out.Cookies[k] = v
		}
		out.DeletedCookies = append(out.DeletedCookies, a.DeletedCookies...)
	}
	if len(a.Variables) > 0 || len(a.DeletedVariables) > 0 {
		out.Variables = make(map[string]string, len(a.Variables))
		for k, v := range a.Variables {
			out.Variables[k] = v
		}
		out.DeletedVariables = append(out.DeletedVariables, a.DeletedVariables...)
	}
	for _, k := range b.DeletedCookies {
		if out.Cookies != nil {
			delete(out.Cookies, k)
		}
		if !containsString(out.DeletedCookies, k) {
			out.DeletedCookies = append(out.DeletedCookies, k)
		}
	}
	for k, v := range b.Cookies {
		if out.Cookies == nil {
			out.Cookies = make(map[string]string)
		}
		out.Cookies[k] = v
		out.DeletedCookies = removeString(out.DeletedCookies, k)
	}
	for _, k := range b.DeletedVariables {
		if out.Variables != nil {
			delete(out.Variables, k)
		}
		if !containsString(out.DeletedVariables, k) {
			out.DeletedVariables = append(out.DeletedVariables, k)
		}
	}
	for k, v := range b.Variables {
		if out.Variables == nil {
			out.Variables = make(map[string]string)
		}
		out.Variables[k] = v
		out.DeletedVariables = removeString(out.DeletedVariables, k)
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func removeString(list []string, drop string) []string {
	if len(list) == 0 {
		return list
	}
	out := list[:0]
	for _, v := range list {
		if v != drop {
			out = append(out, v)
		}
	}
	return out
}
