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
	// hotCachePopulateTimeout bounds detached singleflight population copies so a
	// canceled leader cannot poison followers while a hung FUSE mount still times out.
	hotCachePopulateTimeout = 5 * time.Minute
	hotCacheMaxGenEntries   = 65536
)

// IsCompressibleTextMIME reports whether mime is a text book format (TXT, MD, FB2)
// eligible for pre-compressed .gz sidecar serving.
func IsCompressibleTextMIME(mime string) bool {
	base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(mime)), ";")
	base = strings.TrimSpace(base)
	return strings.HasPrefix(base, "text/") || base == "application/x-fictionbook+xml"
}

type hotCacheEntry struct {
	hash     string
	binPath  string
	binSize  int64
	gzPath   string
	gzSize   int64
	refCount int
	evicted  bool
}

func (e *hotCacheEntry) totalBytes() int64 {
	return e.binSize + e.gzSize
}

// HotCacheOpenResult holds an already-opened file handle returned by HotCache.ResolveOpen.
// Because the handle is opened while the cache entry is pinned under hc.mu, concurrent LRU
// eviction or Delete cannot cause an ENOENT race between path resolution and os.Open.
type HotCacheOpenResult struct {
	File   *os.File
	Size   int64
	IsGzip bool
	Cached bool
}

type hotCacheResolved struct {
	servePath string
	gzPath    string
	gzSize    int64
	cached    bool
}

// HotCache is a content-addressed local SSD LRU disk cache for immutable library book files,
// with optional pre-compressed .gz sidecars for compressible text books (TXT/MD/FB2).
type HotCache struct {
	dir          string
	maxBytes     int64
	maxFileBytes int64

	mu          sync.Mutex
	entries     map[string]*list.Element
	lru         *list.List // front = MRU
	totalBytes  int64
	gen         map[string]uint64
	genBase     uint64
	pinnedPaths map[string]int // active pin counts by deterministic file path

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
		gen:          make(map[string]uint64),
		pinnedPaths:  make(map[string]int),
	}
	if maxBytes <= 0 {
		hc.maxBytes = 0
		hc.maxFileBytes = 0
		return hc, nil
	}
	hc.maxFileBytes = clampHotCacheFileBytes(hc.maxFileBytes, hc.maxBytes)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	hc.scanExisting()
	return hc, nil
}

// clampHotCacheFileBytes guarantees a single cached entry stays strictly below the
// total cache budget so one file cannot immediately self-evict or cause 1-slot thrashing.
func clampHotCacheFileBytes(maxFile, maxBytes int64) int64 {
	if maxBytes <= 1 {
		return 0
	}
	ceiling := maxBytes - 1
	if maxFile <= 0 || maxFile > ceiling {
		return ceiling
	}
	return maxFile
}

// Enabled reports whether the hot cache has a positive byte budget.
func (hc *HotCache) Enabled() bool {
	return hc != nil && hc.maxBytes > 0
}

// SetMaxFileBytes overrides the per-file cache threshold (clamped below maxBytes).
func (hc *HotCache) SetMaxFileBytes(n int64) {
	if hc == nil {
		return
	}
	hc.mu.Lock()
	if hc.maxBytes > 0 {
		hc.maxFileBytes = clampHotCacheFileBytes(n, hc.maxBytes)
	} else {
		hc.maxFileBytes = 0
	}
	hc.mu.Unlock()
}

func (hc *HotCache) entryPaths(hash string) (binPath, gzPath string) {
	sub := filepath.Join(hc.dir, hash[:2])
	return filepath.Join(sub, hash+".bin"), filepath.Join(sub, hash+".gz")
}

func (hc *HotCache) currentGenLocked(hash string) uint64 {
	return hc.genBase + hc.gen[hash]
}

func (hc *HotCache) bumpGenLocked(hash string) {
	if hc.gen == nil {
		hc.gen = make(map[string]uint64)
	}
	if len(hc.gen) >= hotCacheMaxGenEntries {
		hc.genBase++
		clear(hc.gen)
	}
	hc.gen[hash]++
}

func (hc *HotCache) pinLocked(ent *hotCacheEntry) (binPath, gzPath string) {
	ent.refCount++
	if hc.pinnedPaths == nil {
		hc.pinnedPaths = make(map[string]int)
	}
	if ent.binPath != "" {
		binPath = ent.binPath
		hc.pinnedPaths[binPath]++
	}
	if ent.gzPath != "" {
		gzPath = ent.gzPath
		hc.pinnedPaths[gzPath]++
	}
	return binPath, gzPath
}

func (hc *HotCache) livePathsForHashLocked(hash string) (binPath, gzPath string) {
	if el, ok := hc.entries[hash]; ok {
		live := el.Value.(*hotCacheEntry)
		return live.binPath, live.gzPath
	}
	return "", ""
}

func (hc *HotCache) filterRemovableLocked(hash string, paths ...string) []string {
	liveBin, liveGZ := hc.livePathsForHashLocked(hash)
	var out []string
	for _, p := range paths {
		if p == "" || hc.pinnedPaths[p] > 0 || p == liveBin || p == liveGZ {
			continue
		}
		out = append(out, p)
	}
	return out
}

func (hc *HotCache) unpin(ent *hotCacheEntry, pinnedBin, pinnedGZ string) {
	if ent == nil {
		return
	}
	var toRemove []string
	hc.mu.Lock()
	if ent.refCount > 0 {
		ent.refCount--
	}
	decPin := func(p string) {
		if p == "" {
			return
		}
		if n := hc.pinnedPaths[p]; n <= 1 {
			delete(hc.pinnedPaths, p)
		} else {
			hc.pinnedPaths[p] = n - 1
		}
	}
	decPin(pinnedBin)
	decPin(pinnedGZ)
	if ent.evicted && ent.refCount == 0 {
		toRemove = hc.filterRemovableLocked(ent.hash, ent.binPath, ent.gzPath)
		ent.binPath, ent.gzPath = "", ""
	}
	hc.mu.Unlock()
	removeFiles(toRemove...)
}

func removeFiles(paths ...string) {
	for _, p := range paths {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}

func validGzipFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return false
	}
	_ = zr.Close()
	return true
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
		validBins := make(map[string]os.FileInfo)
		var gzFiles []string
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			name := f.Name()
			full := filepath.Join(shDir, name)
			if strings.Contains(name, ".part-") {
				_ = os.Remove(full)
				continue
			}
			if strings.HasSuffix(name, ".gz") {
				gzFiles = append(gzFiles, name)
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
			if err != nil {
				continue
			}
			if info.Size() <= 0 || (hc.maxFileBytes > 0 && info.Size() > hc.maxFileBytes) || info.Size() >= hc.maxBytes {
				_ = os.Remove(full)
				continue
			}
			validBins[hash] = info
		}
		// Clean orphan, 0-byte, or corrupt .gz files before accounting live entries.
		validGZs := make(map[string]int64)
		for _, name := range gzFiles {
			full := filepath.Join(shDir, name)
			hash := strings.TrimSuffix(name, ".gz")
			binInfo, hasBin := validBins[hash]
			if !hasBin {
				_ = os.Remove(full)
				continue
			}
			ginfo, gerr := os.Stat(full)
			if gerr != nil || ginfo.IsDir() || ginfo.Size() <= 0 || binInfo.Size()+ginfo.Size() > hc.maxBytes || !validGzipFile(full) {
				_ = os.Remove(full)
				continue
			}
			validGZs[hash] = ginfo.Size()
		}
		for hash, info := range validBins {
			binPath, gzPath := hc.entryPaths(hash)
			var gzSize int64
			var actualGZ string
			if gs, ok := validGZs[hash]; ok {
				actualGZ = gzPath
				gzSize = gs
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
	for i := range items {
		ent := items[i].entry
		el := hc.lru.PushFront(&ent)
		hc.entries[ent.hash] = el
		hc.totalBytes += ent.totalBytes()
	}
	toRemove := hc.evictLocked()
	hc.mu.Unlock()
	removeFiles(toRemove...)
}

// ResolveOpen returns an open file handle for hash (preferring the pre-compressed .gz
// sidecar when preferGzip is true and available), falling back transparently to srcPath
// if caching is disabled, bypassed, or evicted concurrently.
func (hc *HotCache) ResolveOpen(ctx context.Context, hash, srcPath string, origSize int64, wantGzipSidecar, preferGzip bool) (*HotCacheOpenResult, error) {
	openSource := func() (*HotCacheOpenResult, error) {
		f, err := os.Open(srcPath)
		if err != nil {
			return nil, err
		}
		return &HotCacheOpenResult{File: f, Size: origSize, IsGzip: false, Cached: false}, nil
	}
	if hc == nil || !hc.Enabled() || !IsHash(hash) || origSize <= 0 {
		return openSource()
	}

	tryOpenPinned := func() (*HotCacheOpenResult, bool) {
		hc.mu.Lock()
		el, ok := hc.entries[hash]
		if !ok {
			hc.mu.Unlock()
			return nil, false
		}
		ent := el.Value.(*hotCacheEntry)
		if ent.binSize != origSize {
			removed := hc.evictElementLocked(el)
			hc.mu.Unlock()
			removeFiles(removed...)
			return nil, false
		}
		hc.lru.MoveToFront(el)
		pinnedBin, pinnedGZ := hc.pinLocked(ent)
		binPath, gzPath, gzSize := ent.binPath, ent.gzPath, ent.gzSize
		hc.mu.Unlock()

		if wantGzipSidecar && gzPath == "" {
			if gp, gs, gerr := hc.ensureGzipSidecar(hash, binPath, origSize); gerr == nil {
				gzPath, gzSize = gp, gs
			}
		}
		if preferGzip && gzPath != "" && gzSize > 0 {
			if gzf, gerr := os.Open(gzPath); gerr == nil {
				hc.unpin(ent, pinnedBin, pinnedGZ)
				return &HotCacheOpenResult{File: gzf, Size: gzSize, IsGzip: true, Cached: true}, true
			}
		}
		bf, berr := os.Open(binPath)
		hc.unpin(ent, pinnedBin, pinnedGZ)
		if berr == nil {
			return &HotCacheOpenResult{File: bf, Size: origSize, IsGzip: false, Cached: true}, true
		}
		if errors.Is(berr, os.ErrNotExist) {
			hc.mu.Lock()
			if curEl, ok := hc.entries[hash]; ok && curEl == el {
				removed := hc.evictElementLocked(curEl)
				hc.mu.Unlock()
				removeFiles(removed...)
			} else {
				hc.mu.Unlock()
			}
		}
		return nil, false
	}

	if res, ok := tryOpenPinned(); ok {
		return res, nil
	}

	_, _, _, cached, err := hc.Resolve(ctx, hash, srcPath, origSize, wantGzipSidecar)
	if err != nil {
		return nil, err
	}
	if cached {
		if res, ok := tryOpenPinned(); ok {
			return res, nil
		}
	}
	return openSource()
}

// Resolve returns a local SSD path (and optional .gz sidecar path + size) for hash,
// streaming from srcPath into the cache on miss via singleflight.
// Files exceeding maxFileBytes (always clamped below maxBytes) or when caching is disabled
// bypass the cache and return srcPath.
func (hc *HotCache) Resolve(ctx context.Context, hash, srcPath string, origSize int64, wantGzipSidecar bool) (servePath, gzPath string, gzSize int64, cached bool, err error) {
	if hc == nil || !hc.Enabled() || !IsHash(hash) || origSize <= 0 {
		return srcPath, "", 0, false, nil
	}
	if err := ctx.Err(); err != nil {
		return "", "", 0, false, err
	}
	hc.mu.Lock()
	maxFile := clampHotCacheFileBytes(hc.maxFileBytes, hc.maxBytes)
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
		removed := hc.evictElementLocked(el)
		hc.mu.Unlock()
		removeFiles(removed...)
	} else {
		hc.mu.Unlock()
	}
	if maxFile <= 0 || origSize > maxFile || origSize >= hc.maxBytes {
		return srcPath, "", 0, false, nil
	}

	ch := hc.sf.DoChan(hash, func() (any, error) {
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
					return hotCacheResolved{servePath: sp, gzPath: gp, gzSize: gs, cached: true}, nil
				}
			}
			removed := hc.evictElementLocked(el)
			hc.mu.Unlock()
			removeFiles(removed...)
		} else {
			hc.mu.Unlock()
		}

		// Detached bounded context prevents one canceled leader from poisoning followers
		// while still bounding hung reads.
		workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hotCachePopulateTimeout)
		defer cancel()

		ent, stored, popErr := hc.populateFromFile(workCtx, hash, srcPath, origSize, wantGzipSidecar)
		if popErr != nil {
			return nil, popErr
		}
		if !stored {
			return hotCacheResolved{servePath: srcPath, cached: false}, nil
		}
		return hotCacheResolved{servePath: ent.binPath, gzPath: ent.gzPath, gzSize: ent.gzSize, cached: true}, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return "", "", 0, false, res.Err
		}
		r, ok := res.Val.(hotCacheResolved)
		if !ok || r.servePath == "" {
			// Singleflight leader (e.g. StoreFromLocalFile) did not store a usable path;
			// fall back cleanly to srcPath without panicking.
			return srcPath, "", 0, false, nil
		}
		// If a non-gzip leader won singleflight while a gzip follower joined, build the sidecar now.
		if r.cached && wantGzipSidecar && r.gzPath == "" {
			if gp, gs, gerr := hc.ensureGzipSidecar(hash, r.servePath, origSize); gerr == nil {
				r.gzPath, r.gzSize = gp, gs
			}
		}
		return r.servePath, r.gzPath, r.gzSize, r.cached, nil
	case <-ctx.Done():
		return "", "", 0, false, ctx.Err()
	}
}

// StoreFromLocalFile warms the hot cache from an already-local temporary file (e.g. during ingest)
// so subsequent downloads do not hit FUSE. Errors are intentionally ignored (best-effort warm).
func (hc *HotCache) StoreFromLocalFile(hash, localPath string, origSize int64, compressible bool) {
	if hc == nil || !hc.Enabled() || !IsHash(hash) || origSize <= 0 {
		return
	}
	hc.mu.Lock()
	maxFile := clampHotCacheFileBytes(hc.maxFileBytes, hc.maxBytes)
	if _, ok := hc.entries[hash]; ok {
		hc.mu.Unlock()
		return
	}
	hc.mu.Unlock()
	if maxFile <= 0 || origSize > maxFile || origSize >= hc.maxBytes {
		return
	}
	_, _, _ = hc.sf.Do(hash, func() (any, error) {
		hc.mu.Lock()
		if el, ok := hc.entries[hash]; ok {
			ent := el.Value.(*hotCacheEntry)
			if ent.binSize == origSize {
				if _, serr := os.Stat(ent.binPath); serr == nil {
					hc.lru.MoveToFront(el)
					r := hotCacheResolved{servePath: ent.binPath, gzPath: ent.gzPath, gzSize: ent.gzSize, cached: true}
					hc.mu.Unlock()
					return r, nil
				}
			}
			hc.mu.Unlock()
			return hotCacheResolved{servePath: "", cached: false}, nil
		}
		hc.mu.Unlock()
		workCtx, cancel := context.WithTimeout(context.Background(), hotCachePopulateTimeout)
		defer cancel()
		ent, stored, err := hc.populateFromFile(workCtx, hash, localPath, origSize, compressible)
		if err != nil {
			return nil, err
		}
		if !stored {
			return hotCacheResolved{servePath: "", cached: false}, nil
		}
		return hotCacheResolved{servePath: ent.binPath, gzPath: ent.gzPath, gzSize: ent.gzSize, cached: true}, nil
	})
}

// PopulateFromReader populates the hot cache from an arbitrary streaming reader factory
// (such as BlobStore.Open in S3 mode) via singleflight and returns the cached .bin path
// when stored, or ("", nil) when caching is disabled or bypassed by size limits.
func (hc *HotCache) PopulateFromReader(ctx context.Context, hash string, origSize int64, makeGZ bool, openFn func(context.Context) (io.ReadCloser, error)) (string, error) {
	if hc == nil || !hc.Enabled() || !IsHash(hash) || origSize <= 0 || openFn == nil {
		return "", nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	hc.mu.Lock()
	maxFile := clampHotCacheFileBytes(hc.maxFileBytes, hc.maxBytes)
	if el, ok := hc.entries[hash]; ok {
		ent := el.Value.(*hotCacheEntry)
		if ent.binSize == origSize {
			if _, serr := os.Stat(ent.binPath); serr == nil {
				hc.lru.MoveToFront(el)
				bp := ent.binPath
				hc.mu.Unlock()
				return bp, nil
			}
		}
		removed := hc.evictElementLocked(el)
		hc.mu.Unlock()
		removeFiles(removed...)
	} else {
		hc.mu.Unlock()
	}
	if maxFile <= 0 || origSize > maxFile || origSize >= hc.maxBytes {
		return "", nil
	}

	ch := hc.sf.DoChan(hash, func() (any, error) {
		hc.mu.Lock()
		if el, ok := hc.entries[hash]; ok {
			ent := el.Value.(*hotCacheEntry)
			if ent.binSize == origSize {
				if _, serr := os.Stat(ent.binPath); serr == nil {
					hc.lru.MoveToFront(el)
					r := hotCacheResolved{servePath: ent.binPath, gzPath: ent.gzPath, gzSize: ent.gzSize, cached: true}
					hc.mu.Unlock()
					return r, nil
				}
			}
			removed := hc.evictElementLocked(el)
			hc.mu.Unlock()
			removeFiles(removed...)
		} else {
			hc.mu.Unlock()
		}
		workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hotCachePopulateTimeout)
		defer cancel()
		ent, stored, err := hc.populateFromStream(workCtx, hash, origSize, makeGZ, openFn)
		if err != nil {
			return nil, err
		}
		if !stored {
			return hotCacheResolved{servePath: "", cached: false}, nil
		}
		return hotCacheResolved{servePath: ent.binPath, gzPath: ent.gzPath, gzSize: ent.gzSize, cached: true}, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
		r, ok := res.Val.(hotCacheResolved)
		if !ok || !r.cached || r.servePath == "" {
			return "", nil
		}
		return r.servePath, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// ResolveLocalPath returns a pinned local SSD path for hash, fetching from openFn on miss.
// Callers MUST invoke the returned release callback when finished reading the file so LRU
// eviction cannot unlink it while in use. Returns ("", nil, false, nil) when caching is
// disabled or the object exceeds cache limits.
func (hc *HotCache) ResolveLocalPath(ctx context.Context, hash string, origSize int64, openFn func(context.Context) (io.ReadCloser, error)) (string, func(), bool, error) {
	if hc == nil || !hc.Enabled() || !IsHash(hash) || origSize <= 0 || openFn == nil {
		return "", nil, false, nil
	}
	tryPin := func() (string, func(), bool) {
		hc.mu.Lock()
		el, ok := hc.entries[hash]
		if !ok {
			hc.mu.Unlock()
			return "", nil, false
		}
		ent := el.Value.(*hotCacheEntry)
		if ent.binSize != origSize {
			removed := hc.evictElementLocked(el)
			hc.mu.Unlock()
			removeFiles(removed...)
			return "", nil, false
		}
		hc.lru.MoveToFront(el)
		pinnedBin, pinnedGZ := hc.pinLocked(ent)
		bp := ent.binPath
		hc.mu.Unlock()
		if _, err := os.Stat(bp); err != nil {
			hc.unpin(ent, pinnedBin, pinnedGZ)
			if errors.Is(err, os.ErrNotExist) {
				hc.mu.Lock()
				if curEl, ok := hc.entries[hash]; ok && curEl == el {
					removed := hc.evictElementLocked(curEl)
					hc.mu.Unlock()
					removeFiles(removed...)
				} else {
					hc.mu.Unlock()
				}
			}
			return "", nil, false
		}
		var once sync.Once
		return bp, func() { once.Do(func() { hc.unpin(ent, pinnedBin, pinnedGZ) }) }, true
	}

	if bp, rel, ok := tryPin(); ok {
		return bp, rel, true, nil
	}
	bp, err := hc.PopulateFromReader(ctx, hash, origSize, false, openFn)
	if err != nil || bp == "" {
		return "", nil, false, err
	}
	if bp, rel, ok := tryPin(); ok {
		return bp, rel, true, nil
	}
	return "", nil, false, nil
}

// Delete evicts hash from memory and removes its cached files from disk.
// A per-hash generation counter prevents concurrent in-flight populateFromFile or
// ensureGzipSidecar calls from resurrecting the deleted entry.
func (hc *HotCache) Delete(hash string) {
	if hc == nil || !IsHash(hash) {
		return
	}
	hc.mu.Lock()
	hc.bumpGenLocked(hash)
	var toRemove []string
	if el, ok := hc.entries[hash]; ok {
		toRemove = hc.evictElementLocked(el)
	} else {
		binPath, gzPath := hc.entryPaths(hash)
		toRemove = hc.filterRemovableLocked(hash, binPath, gzPath)
	}
	hc.mu.Unlock()
	removeFiles(toRemove...)
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func (hc *HotCache) populateFromFile(ctx context.Context, hash, srcPath string, origSize int64, makeGZ bool) (hotCacheEntry, bool, error) {
	return hc.populateFromStream(ctx, hash, origSize, makeGZ, func(context.Context) (io.ReadCloser, error) {
		return os.Open(srcPath)
	})
}

func (hc *HotCache) populateFromStream(ctx context.Context, hash string, origSize int64, makeGZ bool, openFn func(context.Context) (io.ReadCloser, error)) (hotCacheEntry, bool, error) {
	hc.mu.Lock()
	startGen := hc.currentGenLocked(hash)
	hc.mu.Unlock()

	in, err := openFn(ctx)
	if err != nil {
		return hotCacheEntry{}, false, err
	}
	defer in.Close()

	binPath, gzPath := hc.entryPaths(hash)
	if err := os.MkdirAll(filepath.Dir(binPath), 0o750); err != nil {
		return hotCacheEntry{}, false, err
	}
	suffix := ".part-" + uuid.NewString()[:8]
	binTmp := binPath + suffix
	binOut, err := os.OpenFile(binTmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return hotCacheEntry{}, false, err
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

	n, copyErr := io.Copy(dst, ctxReader{ctx: ctx, r: in})
	if copyErr != nil {
		return hotCacheEntry{}, false, copyErr
	}
	if origSize > 0 && n != origSize {
		return hotCacheEntry{}, false, errors.New("hotcache: source size mismatch")
	}
	if err := binOut.Sync(); err != nil {
		return hotCacheEntry{}, false, err
	}
	if err := binOut.Close(); err != nil {
		return hotCacheEntry{}, false, err
	}

	var gzReady bool
	var gzSize int64
	if gzWriter != nil {
		if err := gzWriter.Close(); err == nil {
			gzWriter = nil
			if err := gzOut.Sync(); err == nil {
				if err := gzOut.Close(); err == nil {
					gzOut = nil
					if st, serr := os.Stat(gzTmp); serr == nil && st.Size() > 0 {
						gzReady = true
						gzSize = st.Size()
					}
				}
			}
		}
	}

	// Atomically check generation, budget fit, and rename under hc.mu so Delete() cannot race
	// between generation check and rename, and an entry that exceeds maxBytes is never inserted
	// only to be immediately evicted.
	hc.mu.Lock()
	if hc.currentGenLocked(hash) != startGen {
		hc.mu.Unlock()
		return hotCacheEntry{}, false, nil
	}
	maxFile := clampHotCacheFileBytes(hc.maxFileBytes, hc.maxBytes)
	if maxFile <= 0 || n > maxFile || n >= hc.maxBytes {
		hc.mu.Unlock()
		return hotCacheEntry{}, false, nil
	}
	if gzReady && n+gzSize > hc.maxBytes {
		// Drop .gz sidecar rather than exceeding total cache budget.
		gzReady = false
		gzSize = 0
	}
	needBytes := n
	if gzReady {
		needBytes += gzSize
	}
	if !hc.canAccommodateLocked(hash, needBytes) {
		hc.mu.Unlock()
		return hotCacheEntry{}, false, nil
	}
	if err := os.Rename(binTmp, binPath); err != nil {
		hc.mu.Unlock()
		return hotCacheEntry{}, false, err
	}
	cleanupBin = false

	var actualGZ string
	var actualGZSize int64
	if gzReady {
		if rerr := os.Rename(gzTmp, gzPath); rerr == nil {
			cleanupGZ = false
			actualGZ = gzPath
			actualGZSize = gzSize
		}
	}

	ent := hotCacheEntry{
		hash:    hash,
		binPath: binPath,
		binSize: n,
		gzPath:  actualGZ,
		gzSize:  actualGZSize,
	}
	toRemove := hc.upsertEntryLocked(ent)
	hc.mu.Unlock()
	removeFiles(toRemove...)
	return ent, true, nil
}

func (hc *HotCache) ensureGzipSidecar(hash, binPath string, origSize int64) (string, int64, error) {
	type gzRes struct {
		path string
		size int64
	}
	v, err, _ := hc.gzSF.Do(hash, func() (any, error) {
		hc.mu.Lock()
		startGen := hc.currentGenLocked(hash)
		el, ok := hc.entries[hash]
		if !ok {
			hc.mu.Unlock()
			return nil, os.ErrNotExist
		}
		ent := el.Value.(*hotCacheEntry)
		if ent.gzPath != "" && ent.gzSize > 0 {
			res := gzRes{path: ent.gzPath, size: ent.gzSize}
			hc.mu.Unlock()
			return res, nil
		}
		// Pin entry while reading binPath so eviction/Delete cannot unlink it mid-compression.
		pinnedBin, pinnedGZ := hc.pinLocked(ent)
		hc.mu.Unlock()
		defer hc.unpin(ent, pinnedBin, pinnedGZ)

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
		if err := gzOut.Sync(); err != nil {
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

		// Commit rename under hc.mu only if the entry is still live, same generation, and fits budget.
		hc.mu.Lock()
		curEl, stillLive := hc.entries[hash]
		if !stillLive || curEl != el || hc.currentGenLocked(hash) != startGen {
			hc.mu.Unlock()
			return nil, os.ErrNotExist
		}
		if ent.binSize+st.Size() > hc.maxBytes || !hc.canAccommodateLocked(hash, ent.binSize+st.Size()) {
			hc.mu.Unlock()
			return nil, errors.New("hotcache: gzip sidecar exceeds cache budget")
		}
		if err := os.Rename(gzTmp, gzPath); err != nil {
			hc.mu.Unlock()
			return nil, err
		}
		cleanup = false
		hc.totalBytes -= ent.gzSize
		ent.gzPath = gzPath
		ent.gzSize = st.Size()
		hc.totalBytes += ent.gzSize
		toRemove := hc.evictLocked()
		hc.mu.Unlock()
		removeFiles(toRemove...)
		return gzRes{path: gzPath, size: st.Size()}, nil
	})
	if err != nil {
		return "", 0, err
	}
	res := v.(gzRes)
	return res.path, res.size, nil
}

// canAccommodateLocked reports whether pinned entries (excluding any existing entry for hash)
// leave enough room in maxBytes for needBytes.
func (hc *HotCache) canAccommodateLocked(hash string, needBytes int64) bool {
	if needBytes > hc.maxBytes {
		return false
	}
	var pinned int64
	for el := hc.lru.Front(); el != nil; el = el.Next() {
		ent := el.Value.(*hotCacheEntry)
		if ent.hash == hash {
			continue
		}
		if ent.refCount > 0 {
			pinned += ent.totalBytes()
		}
	}
	return pinned+needBytes <= hc.maxBytes
}

func (hc *HotCache) upsertEntryLocked(ent hotCacheEntry) []string {
	if el, ok := hc.entries[ent.hash]; ok {
		old := el.Value.(*hotCacheEntry)
		hc.totalBytes -= old.totalBytes()
		old.binPath = ent.binPath
		old.binSize = ent.binSize
		old.gzPath = ent.gzPath
		old.gzSize = ent.gzSize
		hc.totalBytes += old.totalBytes()
		hc.lru.MoveToFront(el)
	} else {
		cp := ent
		el := hc.lru.PushFront(&cp)
		hc.entries[ent.hash] = el
		hc.totalBytes += cp.totalBytes()
	}
	return hc.evictLocked()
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

func (hc *HotCache) evictElementLocked(el *list.Element) []string {
	ent := el.Value.(*hotCacheEntry)
	hc.removeElementLocked(el)
	if ent.refCount > 0 {
		ent.evicted = true
		return nil
	}
	return hc.filterRemovableLocked(ent.hash, ent.binPath, ent.gzPath)
}

func (hc *HotCache) evictLocked() []string {
	var toRemove []string
	for hc.totalBytes > hc.maxBytes && hc.lru.Len() > 0 {
		var victim *list.Element
		for el := hc.lru.Back(); el != nil; el = el.Prev() {
			if el.Value.(*hotCacheEntry).refCount == 0 {
				victim = el
				break
			}
		}
		if victim == nil {
			break
		}
		toRemove = append(toRemove, hc.evictElementLocked(victim)...)
	}
	return toRemove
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
