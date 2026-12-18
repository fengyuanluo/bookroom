package library

import (
	"compress/gzip"
	"container/list"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

const (
	// DefaultHotCacheMaxBytes is the default 4 GiB local SSD book hot cache budget.
	DefaultHotCacheMaxBytes int64 = 4 << 30
	// DefaultHotCacheMaxFileBytes bypasses caching for oversized single files.
	DefaultHotCacheMaxFileBytes int64 = 256 << 20
)

// IsCompressibleTextMIME reports whether mime is a text book format (TXT, MD, FB2)
// eligible for pre-compressed .gz sidecar serving.
func IsCompressibleTextMIME(mime string) bool {
	base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(mime)), ";")
	base = strings.TrimSpace(base)
	return strings.HasPrefix(base, "text/") || base == "application/x-fictionbook+xml"
}

type hotCacheEntry struct {
	hash    string
	binPath string
	binSize int64
	gzPath  string
	gzSize  int64
}

func (e *hotCacheEntry) totalBytes() int64 {
	return e.binSize + e.gzSize
}

// HotCache is a content-addressed local SSD LRU disk cache for immutable library book files,
// with optional pre-compressed .gz sidecars for compressible text books (TXT/MD/FB2).
type HotCache struct {
	dir          string
	maxBytes     int64
	maxFileBytes int64

	mu         sync.Mutex
	entries    map[string]*list.Element
	lru        *list.List // front = MRU
	totalBytes int64

	sf   singleflight.Group
	gzSF singleflight.Group
}

// NewHotCache initializes a local SSD hot cache at dir with maxBytes capacity (<=0 disables caching).
func NewHotCache(dir string, maxBytes int64) (*HotCache, error) {
	hc := &HotCache{
		dir:          dir,
		maxBytes:     maxBytes,
		maxFileBytes: DefaultHotCacheMaxFileBytes,
		entries:      make(map[string]*list.Element),
		lru:          list.New(),
	}
	if maxBytes <= 0 {
		hc.maxBytes = 0
		return hc, nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	hc.scanExisting()
	return hc, nil
}

// Enabled reports whether the hot cache has a positive byte budget.
func (hc *HotCache) Enabled() bool {
	return hc != nil && hc.maxBytes > 0
}

// SetMaxFileBytes overrides the per-file cache threshold (primarily for tests).
func (hc *HotCache) SetMaxFileBytes(n int64) {
	if hc == nil {
		return
	}
	hc.mu.Lock()
	hc.maxFileBytes = n
	hc.mu.Unlock()
}

func (hc *HotCache) entryPaths(hash string) (binPath, gzPath string) {
	sub := filepath.Join(hc.dir, hash[:2])
	return filepath.Join(sub, hash+".bin"), filepath.Join(sub, hash+".gz")
}

func (hc *HotCache) scanExisting() {
	type diskItem struct {
		entry   hotCacheEntry
		modTime time.Time
	}
	var items []diskItem
	shards, err := os.ReadDir(hc.dir)
	if err != nil {
		return
	}
	for _, sh := range shards {
		if !sh.IsDir() || len(sh.Name()) != 2 {
			continue
		}
		shDir := filepath.Join(hc.dir, sh.Name())
		files, err := os.ReadDir(shDir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			name := f.Name()
			if strings.Contains(name, ".part-") {
				_ = os.Remove(filepath.Join(shDir, name))
				continue
			}
			if !strings.HasSuffix(name, ".bin") {
				continue
			}
			hash := strings.TrimSuffix(name, ".bin")
			if !IsHash(hash) {
				continue
			}
			info, err := f.Info()
			if err != nil || info.Size() <= 0 {
				continue
			}
			binPath, gzPath := hc.entryPaths(hash)
			var gzSize int64
			var actualGZ string
			if ginfo, gerr := os.Stat(gzPath); gerr == nil && !ginfo.IsDir() && ginfo.Size() > 0 {
				actualGZ = gzPath
				gzSize = ginfo.Size()
			}
			items = append(items, diskItem{
				entry: hotCacheEntry{
					hash:    hash,
					binPath: binPath,
					binSize: info.Size(),
					gzPath:  actualGZ,
					gzSize:  gzSize,
				},
				modTime: info.ModTime(),
			})
		}
	}
	// Oldest first so PushFront places newest at the MRU front.
	sort.Slice(items, func(i, j int) bool {
		return items[i].modTime.Before(items[j].modTime)
	})
	hc.mu.Lock()
	defer hc.mu.Unlock()
	for i := range items {
		ent := items[i].entry
		el := hc.lru.PushFront(&ent)
		hc.entries[ent.hash] = el
		hc.totalBytes += ent.totalBytes()
	}
	hc.evictLocked()
}

// Resolve returns a local SSD path (and optional .gz sidecar path + size) for hash,
// streaming from srcPath into the cache on miss via singleflight.
// Files exceeding maxFileBytes or when caching is disabled bypass the cache and return srcPath.
func (hc *HotCache) Resolve(ctx context.Context, hash, srcPath string, origSize int64, wantGzipSidecar bool) (servePath, gzPath string, gzSize int64, cached bool, err error) {
	if hc == nil || !hc.Enabled() || !IsHash(hash) || origSize <= 0 {
		return srcPath, "", 0, false, nil
	}
	hc.mu.Lock()
	maxFile := hc.maxFileBytes
	el, ok := hc.entries[hash]
	if ok {
		ent := el.Value.(*hotCacheEntry)
		if ent.binSize == origSize {
			if _, serr := os.Stat(ent.binPath); serr == nil {
				hc.lru.MoveToFront(el)
				servePath = ent.binPath
				gzPath = ent.gzPath
				gzSize = ent.gzSize
				hc.mu.Unlock()
				if wantGzipSidecar && gzPath == "" {
					if gp, gs, gerr := hc.ensureGzipSidecar(hash, servePath, origSize); gerr == nil {
						gzPath, gzSize = gp, gs
					}
				}
				return servePath, gzPath, gzSize, true, nil
			}
		}
		// Stale or missing on disk; drop entry and repopulate.
		hc.removeElementLocked(el)
	}
	hc.mu.Unlock()
	if maxFile > 0 && origSize > maxFile {
		return srcPath, "", 0, false, nil
	}

	type resolved struct {
		servePath string
		gzPath    string
		gzSize    int64
		cached    bool
	}
	v, err, _ := hc.sf.Do(hash, func() (any, error) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		// Re-check after winning singleflight.
		hc.mu.Lock()
		if el, ok := hc.entries[hash]; ok {
			ent := el.Value.(*hotCacheEntry)
			if ent.binSize == origSize {
				if _, serr := os.Stat(ent.binPath); serr == nil {
					hc.lru.MoveToFront(el)
					sp, gp, gs := ent.binPath, ent.gzPath, ent.gzSize
					hc.mu.Unlock()
					if wantGzipSidecar && gp == "" {
						if ngp, ngs, gerr := hc.ensureGzipSidecar(hash, sp, origSize); gerr == nil {
							gp, gs = ngp, ngs
						}
					}
					return resolved{servePath: sp, gzPath: gp, gzSize: gs, cached: true}, nil
				}
			}
			hc.removeElementLocked(el)
		}
		hc.mu.Unlock()

		ent, popErr := hc.populateFromFile(hash, srcPath, origSize, wantGzipSidecar)
		if popErr != nil {
			return nil, popErr
		}
		return resolved{servePath: ent.binPath, gzPath: ent.gzPath, gzSize: ent.gzSize, cached: true}, nil
	})
	if err != nil {
		return "", "", 0, false, err
	}
	r := v.(resolved)
	return r.servePath, r.gzPath, r.gzSize, r.cached, nil
}

// StoreFromLocalFile warms the hot cache from an already-local temporary file (e.g. during ingest)
// so subsequent downloads do not hit FUSE. Errors are intentionally ignored (best-effort warm).
func (hc *HotCache) StoreFromLocalFile(hash, localPath string, origSize int64, compressible bool) {
	if hc == nil || !hc.Enabled() || !IsHash(hash) || origSize <= 0 {
		return
	}
	hc.mu.Lock()
	maxFile := hc.maxFileBytes
	if _, ok := hc.entries[hash]; ok {
		hc.mu.Unlock()
		return
	}
	hc.mu.Unlock()
	if maxFile > 0 && origSize > maxFile {
		return
	}
	_, _, _ = hc.sf.Do(hash, func() (any, error) {
		hc.mu.Lock()
		if _, ok := hc.entries[hash]; ok {
			hc.mu.Unlock()
			return nil, nil
		}
		hc.mu.Unlock()
		_, err := hc.populateFromFile(hash, localPath, origSize, compressible)
		return nil, err
	})
}

// Delete evicts hash from memory and removes its cached files from disk.
func (hc *HotCache) Delete(hash string) {
	if hc == nil || !IsHash(hash) {
		return
	}
	hc.mu.Lock()
	if el, ok := hc.entries[hash]; ok {
		hc.removeElementLocked(el)
	}
	hc.mu.Unlock()
	binPath, gzPath := hc.entryPaths(hash)
	_ = os.Remove(binPath)
	_ = os.Remove(gzPath)
	_ = os.Remove(filepath.Dir(binPath))
}

func (hc *HotCache) populateFromFile(hash, srcPath string, origSize int64, makeGZ bool) (hotCacheEntry, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return hotCacheEntry{}, err
	}
	defer in.Close()

	binPath, gzPath := hc.entryPaths(hash)
	if err := os.MkdirAll(filepath.Dir(binPath), 0o750); err != nil {
		return hotCacheEntry{}, err
	}
	suffix := ".part-" + uuid.NewString()[:8]
	binTmp := binPath + suffix
	binOut, err := os.OpenFile(binTmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return hotCacheEntry{}, err
	}
	cleanupBin := true
	defer func() {
		if cleanupBin {
			_ = binOut.Close()
			_ = os.Remove(binTmp)
		}
	}()

	var (
		gzTmp     string
		gzOut     *os.File
		gzWriter  *gzip.Writer
		cleanupGZ bool
		dst       io.Writer = binOut
	)
	if makeGZ {
		gzTmp = gzPath + suffix
		gzOut, err = os.OpenFile(gzTmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
		if err == nil {
			gw, gerr := gzip.NewWriterLevel(gzOut, gzip.BestSpeed)
			if gerr == nil {
				gzWriter = gw
				cleanupGZ = true
				dst = io.MultiWriter(binOut, gzWriter)
			} else {
				_ = gzOut.Close()
				_ = os.Remove(gzTmp)
				gzOut = nil
			}
		}
	}
	defer func() {
		if cleanupGZ {
			if gzWriter != nil {
				_ = gzWriter.Close()
			}
			if gzOut != nil {
				_ = gzOut.Close()
			}
			_ = os.Remove(gzTmp)
		}
	}()

	n, copyErr := io.Copy(dst, in)
	if copyErr != nil {
		return hotCacheEntry{}, copyErr
	}
	if origSize > 0 && n != origSize {
		return hotCacheEntry{}, errors.New("hotcache: source size mismatch")
	}
	if err := binOut.Close(); err != nil {
		return hotCacheEntry{}, err
	}
	if err := os.Rename(binTmp, binPath); err != nil {
		return hotCacheEntry{}, err
	}
	cleanupBin = false

	var actualGZ string
	var gzSize int64
	if gzWriter != nil {
		if err := gzWriter.Close(); err == nil {
			if err := gzOut.Close(); err == nil {
				if st, serr := os.Stat(gzTmp); serr == nil && st.Size() > 0 {
					if rerr := os.Rename(gzTmp, gzPath); rerr == nil {
						cleanupGZ = false
						actualGZ = gzPath
						gzSize = st.Size()
					}
				}
			}
		}
	}

	ent := hotCacheEntry{
		hash:    hash,
		binPath: binPath,
		binSize: n,
		gzPath:  actualGZ,
		gzSize:  gzSize,
	}
	hc.upsertEntry(ent)
	return ent, nil
}

func (hc *HotCache) ensureGzipSidecar(hash, binPath string, origSize int64) (string, int64, error) {
	type gzRes struct {
		path string
		size int64
	}
	v, err, _ := hc.gzSF.Do(hash, func() (any, error) {
		hc.mu.Lock()
		if el, ok := hc.entries[hash]; ok {
			ent := el.Value.(*hotCacheEntry)
			if ent.gzPath != "" && ent.gzSize > 0 {
				res := gzRes{path: ent.gzPath, size: ent.gzSize}
				hc.mu.Unlock()
				return res, nil
			}
		}
		hc.mu.Unlock()

		in, err := os.Open(binPath)
		if err != nil {
			return nil, err
		}
		defer in.Close()

		_, gzPath := hc.entryPaths(hash)
		gzTmp := gzPath + ".part-" + uuid.NewString()[:8]
		gzOut, err := os.OpenFile(gzTmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
		if err != nil {
			return nil, err
		}
		cleanup := true
		defer func() {
			if cleanup {
				_ = gzOut.Close()
				_ = os.Remove(gzTmp)
			}
		}()
		gw, err := gzip.NewWriterLevel(gzOut, gzip.BestSpeed)
		if err != nil {
			return nil, err
		}
		n, copyErr := io.Copy(gw, in)
		if copyErr != nil {
			_ = gw.Close()
			return nil, copyErr
		}
		if err := gw.Close(); err != nil {
			return nil, err
		}
		if err := gzOut.Close(); err != nil {
			return nil, err
		}
		if origSize > 0 && n != origSize {
			return nil, errors.New("hotcache: bin size mismatch")
		}
		st, err := os.Stat(gzTmp)
		if err != nil {
			return nil, err
		}
		if err := os.Rename(gzTmp, gzPath); err != nil {
			return nil, err
		}
		cleanup = false

		hc.mu.Lock()
		if el, ok := hc.entries[hash]; ok {
			ent := el.Value.(*hotCacheEntry)
			hc.totalBytes -= ent.gzSize
			ent.gzPath = gzPath
			ent.gzSize = st.Size()
			hc.totalBytes += ent.gzSize
			hc.evictLocked()
		}
		hc.mu.Unlock()
		return gzRes{path: gzPath, size: st.Size()}, nil
	})
	if err != nil {
		return "", 0, err
	}
	res := v.(gzRes)
	return res.path, res.size, nil
}

func (hc *HotCache) upsertEntry(ent hotCacheEntry) {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	if el, ok := hc.entries[ent.hash]; ok {
		old := el.Value.(*hotCacheEntry)
		hc.totalBytes -= old.totalBytes()
		*old = ent
		hc.totalBytes += old.totalBytes()
		hc.lru.MoveToFront(el)
	} else {
		cp := ent
		el := hc.lru.PushFront(&cp)
		hc.entries[ent.hash] = el
		hc.totalBytes += cp.totalBytes()
	}
	hc.evictLocked()
}

func (hc *HotCache) removeElementLocked(el *list.Element) {
	ent := el.Value.(*hotCacheEntry)
	delete(hc.entries, ent.hash)
	hc.lru.Remove(el)
	hc.totalBytes -= ent.totalBytes()
	if hc.totalBytes < 0 {
		hc.totalBytes = 0
	}
}

func (hc *HotCache) evictLocked() {
	for hc.totalBytes > hc.maxBytes && hc.lru.Len() > 0 {
		back := hc.lru.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*hotCacheEntry)
		hc.removeElementLocked(back)
		_ = os.Remove(ent.binPath)
		if ent.gzPath != "" {
			_ = os.Remove(ent.gzPath)
		}
		_ = os.Remove(filepath.Dir(ent.binPath))
	}
}

// TotalBytes reports the current cached bytes tracked by the LRU (for tests/metrics).
func (hc *HotCache) TotalBytes() int64 {
	if hc == nil {
		return 0
	}
	hc.mu.Lock()
	defer hc.mu.Unlock()
	return hc.totalBytes
}
