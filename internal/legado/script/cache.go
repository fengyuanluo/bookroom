package script

import (
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"fmt"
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

	fileCacheMaxEntryBytes  = 2 << 20   // 2 MiB per entry
	fileCacheMaxSourceBytes = 16 << 20  // 16 MiB per source
	fileCacheMaxGlobalBytes = 128 << 20 // 128 MiB global
)

type cacheEntry struct {
	key       string
	value     string
	expiresAt time.Time
}

// NamespacedCache is an in-memory bounded LRU+TTL cache scoped by source namespace.
type NamespacedCache struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int
	maxValue   int
	bytes      int
	order      *list.List
	entries    map[string]*list.Element
	now        func() time.Time
}

func NewNamespacedCache() *NamespacedCache {
	return &NamespacedCache{
		maxEntries: defaultCacheMaxEntries,
		maxBytes:   defaultCacheMaxBytes,
		maxValue:   defaultCacheMaxValue,
		order:      list.New(),
		entries:    make(map[string]*list.Element),
		now:        time.Now,
	}
}

func namespacedKey(ns, key string) string { return ns + "\x00" + key }

func (c *NamespacedCache) Put(ns, key, value string) bool {
	return c.PutTTL(ns, key, value, 0)
}

func (c *NamespacedCache) PutTTL(ns, key, value string, ttl time.Duration) bool {
	full := namespacedKey(ns, key)
	size := len(full) + len(value)
	c.mu.Lock()
	defer c.mu.Unlock()
	if size > c.maxValue || size > c.maxBytes {
		return false
	}
	c.removeLocked(full)
	entry := &cacheEntry{key: full, value: value}
	if ttl > 0 {
		entry.expiresAt = c.now().Add(ttl)
	}
	c.entries[full] = c.order.PushBack(entry)
	c.bytes += size
	for c.order.Len() > c.maxEntries || c.bytes > c.maxBytes {
		evicted := false
		for elem := c.order.Front(); elem != nil; elem = elem.Next() {
			candidate := elem.Value.(*cacheEntry)
			if !candidate.expiresAt.IsZero() && !c.now().Before(candidate.expiresAt) {
				c.removeLocked(candidate.key)
				evicted = true
				break
			}
		}
		if evicted {
			continue
		}
		c.removeLocked(c.order.Front().Value.(*cacheEntry).key)
	}
	return true
}

func (c *NamespacedCache) Get(ns, key string) (string, bool) {
	full := namespacedKey(ns, key)
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[full]
	if !ok {
		return "", false
	}
	entry := elem.Value.(*cacheEntry)
	if !entry.expiresAt.IsZero() && !c.now().Before(entry.expiresAt) {
		c.removeLocked(full)
		return "", false
	}
	c.order.MoveToBack(elem)
	return entry.value, true
}

func (c *NamespacedCache) Delete(ns, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(namespacedKey(ns, key))
}

func (c *NamespacedCache) removeLocked(full string) {
	elem, ok := c.entries[full]
	if !ok {
		return
	}
	entry := elem.Value.(*cacheEntry)
	c.bytes -= len(entry.key) + len(entry.value)
	c.order.Remove(elem)
	delete(c.entries, full)
}

func (r *Runtime) cacheBindings(runCtx evalContext) map[string]any {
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
			return r.fileCache.PutFile(runCtx.sourceID, key, bytesFromJSVMCtx(runCtx.ctx, nil, value), ttl)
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

type programCache struct {
	mu       sync.Mutex
	capacity int
	order    *list.List
	entries  map[[sha256.Size]byte]*list.Element
}

type programEntry struct {
	key     [sha256.Size]byte
	program *goja.Program
}

func newProgramCache(capacity int) *programCache {
	return &programCache{capacity: capacity, order: list.New(), entries: make(map[[sha256.Size]byte]*list.Element)}
}

type rewriteCache struct {
	mu       sync.Mutex
	capacity int
	order    *list.List
	entries  map[[sha256.Size]byte]*list.Element
}

type rewriteEntry struct {
	key       [sha256.Size]byte
	rewritten string
}

var defaultRewriteCache = &rewriteCache{
	capacity: 1024,
	order:    list.New(),
	entries:  make(map[[sha256.Size]byte]*list.Element),
}

func rewriteDefault(source string) string {
	key := sha256.Sum256([]byte(source))
	defaultRewriteCache.mu.Lock()
	if elem, ok := defaultRewriteCache.entries[key]; ok {
		defaultRewriteCache.order.MoveToBack(elem)
		res := elem.Value.(*rewriteEntry).rewritten
		defaultRewriteCache.mu.Unlock()
		return res
	}
	defaultRewriteCache.mu.Unlock()

	rewritten := rewriteJavaCompatScript(source)

	defaultRewriteCache.mu.Lock()
	defer defaultRewriteCache.mu.Unlock()
	if elem, ok := defaultRewriteCache.entries[key]; ok {
		defaultRewriteCache.order.MoveToBack(elem)
		return elem.Value.(*rewriteEntry).rewritten
	}
	defaultRewriteCache.entries[key] = defaultRewriteCache.order.PushBack(&rewriteEntry{key: key, rewritten: rewritten})
	for defaultRewriteCache.order.Len() > defaultRewriteCache.capacity {
		oldest := defaultRewriteCache.order.Front()
		delete(defaultRewriteCache.entries, oldest.Value.(*rewriteEntry).key)
		defaultRewriteCache.order.Remove(oldest)
	}
	return rewritten
}

func (c *programCache) compile(source string) (*goja.Program, error) {
	return c.compileScript("jsLib", source)
}

func (c *programCache) compileScript(site, source string) (*goja.Program, error) {
	rewritten := rewriteDefault(source)
	key := sha256.Sum256([]byte(site + "\x00" + rewritten))
	c.mu.Lock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToBack(elem)
		prog := elem.Value.(*programEntry).program
		c.mu.Unlock()
		return prog, nil
	}
	c.mu.Unlock()
	program, err := goja.Compile(site, rewritten, false)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToBack(elem)
		return elem.Value.(*programEntry).program, nil
	}
	c.entries[key] = c.order.PushBack(&programEntry{key: key, program: program})
	for c.order.Len() > c.capacity {
		oldest := c.order.Front()
		delete(c.entries, oldest.Value.(*programEntry).key)
		c.order.Remove(oldest)
	}
	return program, nil
}
