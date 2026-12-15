package script

import (
	"context"
	"fmt"
	"testing"
	"time"

	"bookroom/internal/legado/domain"
)

func TestPageSessionCreatesVMOnlyOnFirstEval(t *testing.T) {
	ctx := context.Background()
	rt := NewRuntime(Policy{Timeout: 2 * time.Second})
	src := &domain.BookSource{SourceID: "lazy_src", BookSourceURL: "https://lazy.example.com"}
	ps, err := rt.NewPageSession(ctx, src)
	if err != nil {
		t.Fatalf("NewPageSession: %v", err)
	}
	defer ps.Close()
	if ps.vm != nil {
		t.Fatal("expected no Goja VM before first Eval")
	}
	if ps.slotHeld {
		t.Fatal("expected no VM concurrency slot before first Eval")
	}
	v, err := ps.Eval(ctx, "1+1", nil)
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	if v != int64(2) {
		t.Fatalf("got %v, want 2", v)
	}
	if ps.vm == nil || !ps.slotHeld {
		t.Fatal("expected lazily initialized VM after Eval")
	}
	ps.Close()
	if ps.slotHeld {
		t.Fatal("Close must release lazily acquired VM slot")
	}
}

func TestProgramCacheSharedAcrossRuntimesAndReused(t *testing.T) {
	pc := NewProgramCacheWithRewrite(8, NewRewriteCache(8))
	rw := NewRewriteCache(8)
	p1, err := pc.compileScript("site", "var a = 1; a + 1")
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	p2, err := pc.compileScript("site", "var a = 1; a + 1")
	if err != nil {
		t.Fatalf("compile second: %v", err)
	}
	if p1 != p2 {
		t.Fatal("expected program cache hit returning the same compiled program")
	}
	rewritten1 := rw.Rewrite("var x = 'a'.repeat(2);")
	rewritten2 := rw.Rewrite("var x = 'a'.repeat(2);")
	if rewritten1 != rewritten2 {
		t.Fatal("expected rewrite cache hit to be deterministic")
	}
}

func TestNamespacedCacheShardedAndConstantTimeEviction(t *testing.T) {
	c := NewNamespacedCache()
	if cacheShardCount < 16 {
		t.Fatalf("expected >= 16 cache shards, got %d", cacheShardCount)
	}
	ns := "ns-shard-test"
	sh := c.shard(ns)
	limit := sh.maxEntries
	total := limit + 64
	for i := range total {
		if !c.PutTTL(ns, fmt.Sprintf("k%d", i), "value", 0) {
			t.Fatalf("PutTTL %d failed", i)
		}
	}
	sh.mu.Lock()
	gotEntries := len(sh.entries)
	sh.mu.Unlock()
	if gotEntries != limit {
		t.Fatalf("shard entries = %d, want bounded %d", gotEntries, limit)
	}
	if _, ok := c.Get(ns, "k0"); ok {
		t.Fatal("oldest entry should have been evicted from LRU head")
	}
	if v, ok := c.Get(ns, fmt.Sprintf("k%d", total-1)); !ok || v != "value" {
		t.Fatal("newest entry must remain")
	}
	// TTL expiry is still enforced lazily on Get.
	if !c.PutTTL("expiry-ns", "short", "v", 5*time.Millisecond) {
		t.Fatal("PutTTL short failed")
	}
	time.Sleep(10 * time.Millisecond)
	if _, ok := c.Get("expiry-ns", "short"); ok {
		t.Fatal("expired entry should not be returned")
	}
}
