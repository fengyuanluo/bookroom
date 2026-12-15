package library

import (
	"context"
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
	version int64
	expires time.Time
	nodes   []dupScanNode
}

// libCache holds short-lived derived query results keyed by SQLite's commit counter.
type libCache struct {
	mu       sync.Mutex
	tags     *tagsCacheEntry
	facets   map[string]facetsCacheEntry
	dupNodes *dupNodesCacheEntry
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
