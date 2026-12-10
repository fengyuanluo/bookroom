package script

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type fileCacheEntry struct {
	fullKey   string
	sourceID  string
	diskPath  string
	data      []byte
	size      int64
	expiresAt time.Time
}

// FileCache implements cache.putFile/getFile with SHA-256 sourceID namespacing,
// 2 MiB/entry, 16 MiB/source, and 128 MiB global LRU+TTL limits.
type FileCache struct {
	mu          sync.Mutex
	rootDir     string
	maxEntry    int64
	maxSource   int64
	maxGlobal   int64
	globalBytes int64
	sourceBytes map[string]int64
	order       *list.List
	entries     map[string]*list.Element
	now         func() time.Time
}

func NewFileCache(rootDir string) *FileCache {
	return &FileCache{
		rootDir:     rootDir,
		maxEntry:    fileCacheMaxEntryBytes,
		maxSource:   fileCacheMaxSourceBytes,
		maxGlobal:   fileCacheMaxGlobalBytes,
		sourceBytes: make(map[string]int64),
		order:       list.New(),
		entries:     make(map[string]*list.Element),
		now:         time.Now,
	}
}

func fileCacheKey(sourceID, key string) (safeSrc, keyHash, full string) {
	sSum := sha256.Sum256([]byte(sourceID))
	kSum := sha256.Sum256([]byte(key))
	safeSrc = hex.EncodeToString(sSum[:16])
	keyHash = hex.EncodeToString(kSum[:])
	return safeSrc, keyHash, safeSrc + "\x00" + keyHash
}

func (fc *FileCache) PutFile(sourceID, key string, data []byte, ttl time.Duration) bool {
	if int64(len(data)) > fc.maxEntry {
		return false
	}
	safeSrc, keyHash, full := fileCacheKey(sourceID, key)
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.removeLocked(full)

	size := int64(len(data))
	fc.evictExpiredLocked()
	for fc.sourceBytes[safeSrc]+size > fc.maxSource {
		if !fc.evictOldestForSourceLocked(safeSrc) {
			return false
		}
	}
	for fc.globalBytes+size > fc.maxGlobal {
		if !fc.evictOldestLocked() {
			return false
		}
	}

	var diskPath string
	var memData []byte
	if fc.rootDir != "" {
		diskPath = filepath.Join(fc.rootDir, safeSrc, keyHash+".bin")
		if err := os.MkdirAll(filepath.Dir(diskPath), 0o700); err != nil {
			return false
		}
		if err := os.WriteFile(diskPath, data, 0o600); err != nil {
			return false
		}
	} else {
		memData = append([]byte(nil), data...)
	}

	e := &fileCacheEntry{
		fullKey:  full,
		sourceID: safeSrc,
		diskPath: diskPath,
		data:     memData,
		size:     size,
	}
	if ttl > 0 {
		e.expiresAt = fc.now().Add(ttl)
	}
	fc.entries[full] = fc.order.PushBack(e)
	fc.sourceBytes[safeSrc] += size
	fc.globalBytes += size
	return true
}

func (fc *FileCache) GetFile(sourceID, key string) ([]byte, bool) {
	_, _, full := fileCacheKey(sourceID, key)
	fc.mu.Lock()
	defer fc.mu.Unlock()
	elem, ok := fc.entries[full]
	if !ok {
		return nil, false
	}
	e := elem.Value.(*fileCacheEntry)
	if !e.expiresAt.IsZero() && !fc.now().Before(e.expiresAt) {
		fc.removeLocked(full)
		return nil, false
	}
	fc.order.MoveToBack(elem)
	if e.diskPath != "" {
		b, err := os.ReadFile(e.diskPath)
		if err != nil {
			fc.removeLocked(full)
			return nil, false
		}
		return b, true
	}
	return append([]byte(nil), e.data...), true
}

func (fc *FileCache) evictExpiredLocked() {
	now := fc.now()
	for elem := fc.order.Front(); elem != nil; {
		next := elem.Next()
		e := elem.Value.(*fileCacheEntry)
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			fc.removeLocked(e.fullKey)
		}
		elem = next
	}
}

func (fc *FileCache) evictOldestForSourceLocked(safeSrc string) bool {
	for elem := fc.order.Front(); elem != nil; elem = elem.Next() {
		e := elem.Value.(*fileCacheEntry)
		if e.sourceID == safeSrc {
			fc.removeLocked(e.fullKey)
			return true
		}
	}
	return false
}

func (fc *FileCache) evictOldestLocked() bool {
	elem := fc.order.Front()
	if elem == nil {
		return false
	}
	fc.removeLocked(elem.Value.(*fileCacheEntry).fullKey)
	return true
}

func (fc *FileCache) removeLocked(full string) {
	elem, ok := fc.entries[full]
	if !ok {
		return
	}
	e := elem.Value.(*fileCacheEntry)
	fc.globalBytes -= e.size
	fc.sourceBytes[e.sourceID] -= e.size
	if fc.sourceBytes[e.sourceID] <= 0 {
		delete(fc.sourceBytes, e.sourceID)
	}
	if e.diskPath != "" {
		_ = os.Remove(e.diskPath)
	}
	fc.order.Remove(elem)
	delete(fc.entries, full)
}
