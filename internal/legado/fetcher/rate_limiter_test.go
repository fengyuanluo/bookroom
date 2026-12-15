package fetcher

import (
	"context"
	"testing"
)

func TestRateLimiterEvictsLRUAndSkipsActive(t *testing.T) {
	l := newSourceRateLimiter()
	sh := l.shards[0]
	// Seed maxRecords entries directly with deterministic order.
	sh.mu.Lock()
	for i := range sh.maxRecords {
		rec := &rateRecord{key: string(rune('a'+i%26)) + string(rune('0'+i/26)), limit: 1, interval: 1}
		rec.elem = sh.order.PushBack(rec)
		sh.records[rec.key] = rec
	}
	// Mark the first entry active; it must never be evicted.
	first := sh.order.Front().Value.(*rateRecord)
	first.active = 1
	// Add one more record and evict the least recently used inactive one.
	add := &rateRecord{key: "new-key", limit: 1, interval: 1}
	add.elem = sh.order.PushBack(add)
	sh.records[add.key] = add
	sh.evictLocked()
	if _, ok := sh.records[first.key]; !ok {
		t.Fatal("active record must not be evicted")
	}
	if _, ok := sh.records[add.key]; !ok {
		t.Fatal("newly added MRU record must not be evicted")
	}
	if len(sh.records) != sh.maxRecords {
		t.Fatalf("records=%d, want %d", len(sh.records), sh.maxRecords)
	}
	// LRU entry (second oldest) should be gone.
	secondKey := "b0"
	if _, ok := sh.records[secondKey]; ok {
		// The seeded generator may collide; verify the actual second node was removed instead.
		if second := sh.order.Front().Next(); second != nil && second.Value.(*rateRecord).key == secondKey {
			t.Fatal("least-recently-used inactive record should have been evicted")
		}
	}
	sh.mu.Unlock()

	// Basic wait path uses the shard bucket and grants immediately when under limit.
	ctx := context.Background()
	if err := l.wait(ctx, "key-a", "10/1000"); err != nil {
		t.Fatalf("wait: %v", err)
	}
}
