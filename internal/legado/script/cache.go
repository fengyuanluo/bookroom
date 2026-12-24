package script

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"

	"bookroom/internal/legado/platform/redact"
)

const (
	defaultCacheMaxEntries  = 4096
	defaultCacheMaxBytes    = 16 << 20
	defaultCacheMaxValue    = 1 << 20
	defaultLogMaxEntries    = 1000
	defaultLogMaxBytes      = 256 << 10
	defaultProgramCacheSize = 1024
	defaultRewriteCacheSize = 1024
	cacheShardCount         = 16 // power of two

	fileCacheMaxEntryBytes  = 2 << 20  // 2 MiB per entry
	fileCacheMaxSourceBytes = 8 << 20  // 8 MiB per source
	fileCacheMaxGlobalBytes = 32 << 20 // 32 MiB global (was 128 MiB: F-04)

	// F-04/F-10: script compile/rewrite caches are byte-weighted, not just
	// entry-count bounded, and oversized scripts are hard-rejected.
	maxScriptSourceBytes = 2 << 20   // hard reject JS source > 2 MiB
	programCacheMaxBytes = 32 << 20  // weighted (source x2) program cache
	programCacheMaxEntry = 512 << 10 // larger programs compile uncached
	rewriteCacheMaxBytes = 16 << 20
	rewriteCacheMaxEntry = 256 << 10
)

type cacheEntry struct {
	key       string
	value     string
	expiresAt time.Time
}

type cacheShard struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int
	maxValue   int
	bytes      int
	order      *list.List
	entries    map[string]*list.Element
	now        func() time.Time
}

// NamespacedCache is an in-memory bounded LRU+TTL cache scoped by source namespace.
// Namespaces are distributed across cacheShardCount independent shards so concurrent
// source lookups do not contend on one global lock; eviction pops the LRU head in O(1)
// without scanning the whole list for expired entries.
type NamespacedCache struct {
	shards [cacheShardCount]*cacheShard
	now    func() time.Time
}

func NewNamespacedCache() *NamespacedCache {
	now := time.Now
	c := &NamespacedCache{now: now}
	maxEntries := max(1, defaultCacheMaxEntries/cacheShardCount)
	maxBytes := max(1, defaultCacheMaxBytes/cacheShardCount)
	for i := range c.shards {
		c.shards[i] = &cacheShard{
			maxEntries: maxEntries,
			maxBytes:   maxBytes,
			maxValue:   defaultCacheMaxValue,
			order:      list.New(),
			entries:    make(map[string]*list.Element),
			now:        now,
		}
	}
	return c
}

func namespacedKey(ns, key string) string { return ns + "\x00" + key }

func (c *NamespacedCache) shard(ns string) *cacheShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(ns))
	idx := int(h.Sum32()) & (cacheShardCount - 1)
	return c.shards[idx]
}

func (c *NamespacedCache) Put(ns, key, value string) bool {
	return c.PutTTL(ns, key, value, 0)
}

func (c *NamespacedCache) PutTTL(ns, key, value string, ttl time.Duration) bool {
	full := namespacedKey(ns, key)
	size := len(full) + len(value)
	sh := c.shard(ns)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if size > sh.maxValue || size > sh.maxBytes {
		return false
	}
	sh.removeLocked(full)
	entry := &cacheEntry{key: full, value: value}
	if ttl > 0 {
		entry.expiresAt = sh.now().Add(ttl)
	}
	sh.entries[full] = sh.order.PushBack(entry)
	sh.bytes += size
	for sh.order.Len() > sh.maxEntries || sh.bytes > sh.maxBytes {
		front := sh.order.Front()
		if front == nil {
			break
		}
		sh.removeLocked(front.Value.(*cacheEntry).key)
	}
	return true
}

func (c *NamespacedCache) Get(ns, key string) (string, bool) {
	full := namespacedKey(ns, key)
	sh := c.shard(ns)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	elem, ok := sh.entries[full]
	if !ok {
		return "", false
	}
	entry := elem.Value.(*cacheEntry)
	if !entry.expiresAt.IsZero() && !sh.now().Before(entry.expiresAt) {
		sh.removeLocked(full)
		return "", false
	}
	sh.order.MoveToBack(elem)
	return entry.value, true
}

func (c *NamespacedCache) Delete(ns, key string) {
	sh := c.shard(ns)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.removeLocked(namespacedKey(ns, key))
}

func (c *cacheShard) removeLocked(full string) {
	elem, ok := c.entries[full]
	if !ok {
		return
	}
	entry := elem.Value.(*cacheEntry)
	c.bytes -= len(entry.key) + len(entry.value)
	c.order.Remove(elem)
	delete(c.entries, full)
}

func (r *Runtime) cacheBindings(vm *goja.Runtime, runCtx evalContext) map[string]any {
	put := func(key string, value any, saveTime ...int64) {
		var ttl time.Duration
		if len(saveTime) > 0 && saveTime[0] > 0 {
			ttl = time.Duration(saveTime[0]) * time.Second
		}
		r.cache.PutTTL(runCtx.sourceKey, key, cacheValueString(value), ttl)
	}
	get := func(key string, _ ...any) any {
		value, ok := r.cache.Get(runCtx.sourceKey, key)
		if !ok {
			return nil
		}
		return value
	}
	remove := func(key string) {
		r.cache.Delete(runCtx.sourceKey, key)
	}
	return map[string]any{
		"get":           get,
		"put":           put,
		"delete":        remove,
		"getFromMemory": get,
		"putMemory":     func(key string, value any) { put(key, value) },
		"deleteMemory":  remove,
		"getInt": func(key string, def ...int64) int64 {
			v, ok := r.cache.Get(runCtx.sourceKey, key)
			if ok {
				if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
					return n
				}
			}
			if len(def) > 0 {
				return def[0]
			}
			return 0
		},
		"getLong": func(key string, def ...int64) int64 {
			v, ok := r.cache.Get(runCtx.sourceKey, key)
			if ok {
				if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
					return n
				}
			}
			if len(def) > 0 {
				return def[0]
			}
			return 0
		},
		"getDouble": func(key string, def ...float64) float64 {
			v, ok := r.cache.Get(runCtx.sourceKey, key)
			if ok {
				if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
					return f
				}
			}
			if len(def) > 0 {
				return def[0]
			}
			return 0
		},
		"getFloat": func(key string, def ...float64) float64 {
			v, ok := r.cache.Get(runCtx.sourceKey, key)
			if ok {
				if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
					return f
				}
			}
			if len(def) > 0 {
				return def[0]
			}
			return 0
		},
		"getByteArray": func(key string) []byte {
			if v, ok := r.cache.Get(runCtx.sourceKey, key); ok {
				return []byte(v)
			}
			return nil
		},
		"putFile": func(key string, value any, saveTime ...int64) bool {
			var ttl time.Duration
			if len(saveTime) > 0 && saveTime[0] > 0 {
				ttl = time.Duration(saveTime[0]) * time.Second
			}
			data := bytesFromJSVMCtx(runCtx.ctx, vm, value)
			n := int64(len(data))
			if err := runCtx.acquireBytes(n); err != nil {
				return false
			}
			defer runCtx.releaseBytes(n)
			return r.fileCache.PutFile(runCtx.sourceID, key, data, ttl)
		},
		"getFile": func(key string) any {
			b, ok := r.fileCache.GetFile(runCtx.sourceID, key)
			if !ok {
				return nil
			}
			return string(b)
		},
	}
}

func cacheValueString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case []byte:
		return string(typed)
	case map[string]any, []any:
		if encoded, err := json.Marshal(typed); err == nil {
			return string(encoded)
		}
	}
	return fmt.Sprint(value)
}

type logBuffer struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int
	bytes      int
	entries    []string
}

func newLogBuffer(maxEntries, maxBytes int) *logBuffer {
	return &logBuffer{maxEntries: maxEntries, maxBytes: maxBytes}
}

func (b *logBuffer) Append(message string) {
	message = redact.String(message)
	if len(message) > b.maxBytes {
		message = message[:b.maxBytes]
		for len(message) > 0 && !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = append(b.entries, message)
	b.bytes += len(message)
	drop := 0
	for len(b.entries)-drop > b.maxEntries || b.bytes > b.maxBytes {
		b.bytes -= len(b.entries[drop])
		drop++
	}
	if drop > 0 {
		b.entries = append(b.entries[:0], b.entries[drop:]...)
	}
}

func (b *logBuffer) Snapshot() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.entries...)
}

// RewriteCache is the Engine-scoped byte-weighted LRU cache for
// compatibility/RegExpLiteral script rewrites. Keys are SHA-256 hashes so
// the cache does not retain a second full copy of every source, compilation
// is singleflight per key, and entries are bounded by total bytes as well
// as count (F-04/F-10).
type RewriteCache struct {
	mu       sync.Mutex
	capacity int
	maxBytes int64
	bytes    int64
	order    *list.List
	entries  map[string]*list.Element
	inflight map[string]*rewriteCall
}

type rewriteEntry struct {
	key       string
	rewritten string
	size      int64
}

type rewriteCall struct {
	done  chan struct{}
	value string
	err   error
}

func NewRewriteCache(capacity int) *RewriteCache {
	if capacity <= 0 {
		capacity = defaultRewriteCacheSize
	}
	return &RewriteCache{
		capacity: capacity,
		maxBytes: rewriteCacheMaxBytes,
		order:    list.New(),
		entries:  make(map[string]*list.Element),
		inflight: make(map[string]*rewriteCall),
	}
}

func scriptCacheKey(site, source string) string {
	sum := sha256.Sum256([]byte(site + "\x00" + source))
	return hex.EncodeToString(sum[:])
}

func (c *RewriteCache) Rewrite(source string) string {
	out, err := c.RewriteErr(source)
	if err != nil {
		return `throw new RangeError("script AST nesting depth limit exceeded");`
	}
	return out
}

func (c *RewriteCache) RewriteErr(source string) (string, error) {
	if len(source) > maxScriptSourceBytes {
		return "", fmt.Errorf("%w: script source %d bytes exceeds %d byte limit", ErrScriptFailed, len(source), maxScriptSourceBytes)
	}
	if c == nil {
		return rewriteJavaCompatScriptErr(source)
	}
	key := scriptCacheKey("rewrite", source)
	c.mu.Lock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToBack(elem)
		res := elem.Value.(*rewriteEntry).rewritten
		c.mu.Unlock()
		return res, nil
	}
	if pending, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-pending.done
		return pending.value, pending.err
	}
	pending := &rewriteCall{done: make(chan struct{})}
	c.inflight[key] = pending
	c.mu.Unlock()

	rewritten, err := rewriteJavaCompatScriptErr(source)

	c.mu.Lock()
	pending.value = rewritten
	pending.err = err
	delete(c.inflight, key)
	close(pending.done)
	if err != nil {
		c.mu.Unlock()
		return "", err
	}
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToBack(elem)
		res := elem.Value.(*rewriteEntry).rewritten
		c.mu.Unlock()
		return res, nil
	}
	size := int64(len(rewritten)) + 64
	if len(source) <= rewriteCacheMaxEntry && size <= c.maxBytes/4 {
		c.entries[key] = c.order.PushBack(&rewriteEntry{key: key, rewritten: rewritten, size: size})
		c.bytes += size
		for c.order.Len() > c.capacity || c.bytes > c.maxBytes {
			oldest := c.order.Front()
			if oldest == nil {
				break
			}
			ent := oldest.Value.(*rewriteEntry)
			delete(c.entries, ent.key)
			c.order.Remove(oldest)
			c.bytes -= ent.size
		}
	}
	c.mu.Unlock()
	return rewritten, nil
}

// Bytes returns the weighted bytes currently retained (tests/diagnostics).
func (c *RewriteCache) Bytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

var defaultRewriteCache = NewRewriteCache(defaultRewriteCacheSize)

func rewriteDefault(source string) string {
	return defaultRewriteCache.Rewrite(source)
}

func rewriteDefaultErr(source string) (string, error) {
	return defaultRewriteCache.RewriteErr(source)
}

// ProgramCache is the Engine-scoped compiled goja.Program cache: byte-
// weighted LRU, hashed keys, per-key singleflight compilation, and a hard
// 2 MiB script-source limit (F-04/F-10). Programs above the per-entry cap
// still compile and run, they are just not retained.
type ProgramCache struct {
	mu       sync.Mutex
	capacity int
	maxBytes int64
	bytes    int64
	order    *list.List
	entries  map[string]*list.Element
	inflight map[string]*programCall
	rewrite  *RewriteCache
}

type programEntry struct {
	key     string
	program *goja.Program
	size    int64
}

type programCall struct {
	done    chan struct{}
	program *goja.Program
	err     error
}

func NewProgramCache(capacity int) *ProgramCache {
	return NewProgramCacheWithRewrite(capacity, nil)
}

func NewProgramCacheWithRewrite(capacity int, rewrite *RewriteCache) *ProgramCache {
	if capacity <= 0 {
		capacity = defaultProgramCacheSize
	}
	if rewrite == nil {
		rewrite = defaultRewriteCache
	}
	return &ProgramCache{
		capacity: capacity,
		maxBytes: programCacheMaxBytes,
		order:    list.New(),
		entries:  make(map[string]*list.Element),
		inflight: make(map[string]*programCall),
		rewrite:  rewrite,
	}
}

// Bytes returns the weighted bytes currently retained (tests/diagnostics).
func (c *ProgramCache) Bytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

func (c *ProgramCache) compile(source string) (*goja.Program, error) {
	return c.compileScript("jsLib", source)
}

func (c *ProgramCache) compileScript(site, source string) (*goja.Program, error) {
	if len(source) > maxScriptSourceBytes {
		return nil, fmt.Errorf("%w: script source %d bytes exceeds %d byte limit", ErrScriptFailed, len(source), maxScriptSourceBytes)
	}
	key := scriptCacheKey(site, source)
	c.mu.Lock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToBack(elem)
		prog := elem.Value.(*programEntry).program
		c.mu.Unlock()
		return prog, nil
	}
	if pending, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-pending.done
		return pending.program, pending.err
	}
	pending := &programCall{done: make(chan struct{})}
	c.inflight[key] = pending
	c.mu.Unlock()

	var (
		rewritten string
		err       error
	)
	if c.rewrite != nil {
		rewritten, err = c.rewrite.RewriteErr(source)
	} else {
		rewritten, err = rewriteDefaultErr(source)
	}
	var program *goja.Program
	if err == nil {
		program, err = goja.Compile(site, rewritten, false)
	} else {
		err = fmt.Errorf("%w: %v", ErrScriptFailed, err)
	}

	c.mu.Lock()
	pending.program, pending.err = program, err
	delete(c.inflight, key)
	close(pending.done)
	if err != nil {
		c.mu.Unlock()
		return nil, err
	}
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToBack(elem)
		prog := elem.Value.(*programEntry).program
		c.mu.Unlock()
		return prog, nil
	}
	// Compiled bytecode + retained strings weigh roughly 2x source size.
	size := int64(len(source))*2 + 256
	if len(source) <= programCacheMaxEntry && size <= c.maxBytes/4 {
		c.entries[key] = c.order.PushBack(&programEntry{key: key, program: program, size: size})
		c.bytes += size
		for c.order.Len() > c.capacity || c.bytes > c.maxBytes {
			oldest := c.order.Front()
			if oldest == nil {
				break
			}
			ent := oldest.Value.(*programEntry)
			delete(c.entries, ent.key)
			c.order.Remove(oldest)
			c.bytes -= ent.size
		}
	}
	c.mu.Unlock()
	return program, nil
}
