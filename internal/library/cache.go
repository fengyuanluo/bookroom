package library

import (
	"context"
	"strconv"
	"sync"
	"time"

	"bookroom/internal/model"
)

// cacheTTL bounds staleness of expensive read-only scans even if a SQLite data_version check
// were to miss an out-of-band change. Committed writes invalidate entries immediately through
// Store.DataVersion.
const cacheTTL = 2 * time.Second

type tagsCacheEntry struct {
	version int64
	expires time.Time
	tags    []model.TagCount
}

type facetsCacheEntry struct {
	version int64
	expires time.Time
	facets  ExploreFacets
}

type dupNodesCacheEntry struct {
	version  int64
	expires  time.Time
	nodes    []dupScanNode
	clusters []dupCluster
}

type countCacheEntry struct {
	version int64
	expires time.Time
	n       int
}

type flightCall struct {
	done chan struct{}
	val  any
	err  error
}

// maxDupCacheNodes bounds the resident duplicate-node/cluster cache (F-34); larger
// libraries recompute per request (still singleflight-coalesced) instead of pinning RAM.
const maxDupCacheNodes = 250000

// libCache holds short-lived derived query results keyed by SQLite's commit counter.
type libCache struct {
	mu       sync.Mutex
	tags     *tagsCacheEntry
	facets   map[string]facetsCacheEntry
	dupNodes *dupNodesCacheEntry
	counts   map[string]countCacheEntry
	flights  map[string]*flightCall
}

// doFlight coalesces concurrent loads for key (F-34): one leader runs load, followers
// share its result. The leader load runs on a detached, time-bounded context so one
// caller's cancellation cannot poison followers (foundation contract §6).
func (s *Service) doFlight(ctx context.Context, key string, load func(context.Context) (any, error)) (any, error) {
	s.cache.mu.Lock()
	if s.cache.flights == nil {
		s.cache.flights = make(map[string]*flightCall)
	}
	if call, ok := s.cache.flights[key]; ok {
		s.cache.mu.Unlock()
		select {
		case <-call.done:
			return call.val, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &flightCall{done: make(chan struct{})}
	s.cache.flights[key] = call
	s.cache.mu.Unlock()

	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer func() {
		cancel()
		s.cache.mu.Lock()
		delete(s.cache.flights, key)
		s.cache.mu.Unlock()
		close(call.done)
	}()
	call.val, call.err = load(loadCtx)
	return call.val, call.err
}

func (s *Service) cacheVersion(ctx context.Context) (int64, bool) {
	if s == nil || s.st == nil {
		return 0, false
	}
	v, err := s.st.DataVersion(ctx)
	if err != nil {
		return 0, false
	}
	return v, true
}

func cloneTags(in []model.TagCount) []model.TagCount {
	if in == nil {
		return []model.TagCount{}
	}
	return append([]model.TagCount(nil), in...)
}

func cloneShelves(in []model.ShelfNode) []model.ShelfNode {
	if in == nil {
		return []model.ShelfNode{}
	}
	return append([]model.ShelfNode(nil), in...)
}

func cloneExploreFacets(in ExploreFacets) ExploreFacets {
	out := ExploreFacets{
		Shelves:   cloneShelves(in.Shelves),
		Tags:      cloneTags(in.Tags),
		Formats:   make(map[string]int, len(in.Formats)),
		WorkTypes: make(map[string]int, len(in.WorkTypes)),
		Statuses:  make(map[string]int, len(in.Statuses)),
	}
	for k, v := range in.Formats {
		out.Formats[k] = v
	}
	for k, v := range in.WorkTypes {
		out.WorkTypes[k] = v
	}
	for k, v := range in.Statuses {
		out.Statuses[k] = v
	}
	return out
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }
