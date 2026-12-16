package lru

import (
	"container/list"
	"sync"
)

// Cache is a concurrency-safe LRU cache bounded by both entry count and,
// when configured, total weighted bytes. GetOrCompute is singleflight per
// key: concurrent callers for the same missing key share one computation
// instead of stampeding the compiler (F-04/F-10/F-42).
type Cache[K comparable, V any] struct {
	mu       sync.Mutex
	capacity int
	maxBytes int64
	sizeOf   func(K, V) int64
	bytes    int64
	order    *list.List
	items    map[K]*list.Element
	inflight map[K]*call[V]
}

type entry[K comparable, V any] struct {
	key   K
	value V
	size  int64
}

type call[V any] struct {
	done  chan struct{}
	value V
}

func New[K comparable, V any](capacity int) *Cache[K, V] {
	return NewWithLimits[K, V](capacity, 0, nil)
}

// NewWithLimits bounds the cache by entries and weighted bytes. Entries
// whose weight exceeds a quarter of maxBytes are computed but not retained,
// so one huge entry cannot flush the whole cache. sizeOf may be nil for
// entry-count-only bounding.
func NewWithLimits[K comparable, V any](capacity int, maxBytes int64, sizeOf func(K, V) int64) *Cache[K, V] {
	if capacity <= 0 {
		capacity = 64
	}
	return &Cache[K, V]{
		capacity: capacity,
		maxBytes: maxBytes,
		sizeOf:   sizeOf,
		order:    list.New(),
		items:    make(map[K]*list.Element, capacity),
		inflight: make(map[K]*call[V]),
	}
}

func (c *Cache[K, V]) weight(key K, value V) int64 {
	if c.sizeOf == nil {
		return 0
	}
	if n := c.sizeOf(key, value); n > 0 {
		return n
	}
	return 0
}

// Bytes returns the current weighted size (0 for count-only caches).
func (c *Cache[K, V]) Bytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

// Len returns the number of retained entries.
func (c *Cache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

func (c *Cache[K, V]) GetOrCompute(key K, compute func() V) V {
	c.mu.Lock()
	if elem, ok := c.items[key]; ok {
		c.order.MoveToFront(elem)
		val := elem.Value.(*entry[K, V]).value
		c.mu.Unlock()
		return val
	}
	if pending, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-pending.done
		return pending.value
	}
	pending := &call[V]{done: make(chan struct{})}
	c.inflight[key] = pending
	c.mu.Unlock()

	computed := compute()

	c.mu.Lock()
	pending.value = computed
	delete(c.inflight, key)
	close(pending.done)
	if elem, ok := c.items[key]; ok {
		c.order.MoveToFront(elem)
		val := elem.Value.(*entry[K, V]).value
		c.mu.Unlock()
		return val
	}
	size := c.weight(key, computed)
	retain := c.maxBytes <= 0 || size <= c.maxBytes/4
	if retain {
		c.items[key] = c.order.PushFront(&entry[K, V]{key: key, value: computed, size: size})
		c.bytes += size
		for c.order.Len() > c.capacity || (c.maxBytes > 0 && c.bytes > c.maxBytes) {
			oldest := c.order.Back()
			if oldest == nil {
				break
			}
			ent := oldest.Value.(*entry[K, V])
			c.order.Remove(oldest)
			delete(c.items, ent.key)
			c.bytes -= ent.size
		}
	}
	c.mu.Unlock()
	return computed
}
