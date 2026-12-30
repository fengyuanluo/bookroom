package library

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"golang.org/x/sync/singleflight"

	"bookroom/internal/apperr"
	"bookroom/internal/blobstore"
)

const (
	// The HTTP contract accepts requested widths 1..2048, but every request is clamped to the
	// largest cache bucket (640) so an arbitrary ?w= can never cause larger renders.
	maxRequestedThumbWidth = 2048
	maxThumbBucketWidth    = 640
	maxThumbSrcDim         = 8192
	maxThumbSrcPixels      = 16_000_000
	maxThumbCacheBytes     = 32 << 20
	maxThumbCacheEntries   = 1024
	maxHashCacheEntries    = 4096
	maxThumbDecodeSlots    = 4
)

var thumbWidthBuckets = [...]int{160, 320, maxThumbBucketWidth}

// thumbDecodeSem bounds concurrent full-resolution image decodes/scales across all requests.
var thumbDecodeSem = make(chan struct{}, maxThumbDecodeSlots)

// BucketThumbWidth validates a requested thumbnail width (1..2048) and snaps it onto one of
// the bounded cache buckets (160, 320, 640); the effective output upper bound is 640.
func BucketThumbWidth(w int) (int, error) {
	if w < 1 || w > maxRequestedThumbWidth {
		return 0, apperr.BadRequest("thumbnail width w must be between 1 and 2048")
	}
	for _, bw := range thumbWidthBuckets {
		if w <= bw {
			return bw, nil
		}
	}
	return maxThumbBucketWidth, nil
}

func acquireThumbDecodeSlot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case thumbDecodeSem <- struct{}{}:
		return func() { <-thumbDecodeSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// CoverResult describes the resolved cover image (original file in storage or resized/cached
// thumbnail bytes) together with its canonical content digest and representation-specific ETag.
type CoverResult struct {
	File      File
	Data      []byte
	CoverHash string
	ETag      string
}

type thumbEntry struct {
	key         string
	useOriginal bool
	data        []byte
	mime        string
	name        string
}

type thumbCache struct {
	mu         sync.Mutex
	entries    map[string]*list.Element
	order      *list.List
	totalBytes int64

	hashes    map[string]*list.Element
	hashOrder *list.List

	sizes     map[string]*list.Element
	sizeOrder *list.List

	sf singleflight.Group
}

type hashCacheEntry struct {
	key  string
	hash string
}

type sizeCacheEntry struct {
	key  string
	size int64
}

func (c *thumbCache) ensureInitLocked() {
	if c.entries == nil {
		c.entries = make(map[string]*list.Element)
		c.order = list.New()
	}
	if c.hashes == nil {
		c.hashes = make(map[string]*list.Element)
		c.hashOrder = list.New()
	}
	if c.sizes == nil {
		c.sizes = make(map[string]*list.Element)
		c.sizeOrder = list.New()
	}
}

func (c *thumbCache) getThumb(key string) (thumbEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return thumbEntry{}, false
	}
	el, ok := c.entries[key]
	if !ok {
		return thumbEntry{}, false
	}
	c.order.MoveToFront(el)
	return el.Value.(thumbEntry), true
}

func (c *thumbCache) putThumb(entry thumbEntry) {
	if int64(len(entry.data)) > maxThumbCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	if el, ok := c.entries[entry.key]; ok {
		prev := el.Value.(thumbEntry)
		c.totalBytes -= int64(len(prev.data))
		el.Value = entry
		c.totalBytes += int64(len(entry.data))
		c.order.MoveToFront(el)
	} else {
		el := c.order.PushFront(entry)
		c.entries[entry.key] = el
		c.totalBytes += int64(len(entry.data))
	}
	for (c.totalBytes > maxThumbCacheBytes || c.order.Len() > maxThumbCacheEntries) && c.order.Len() > 0 {
		back := c.order.Back()
		c.order.Remove(back)
		old := back.Value.(thumbEntry)
		delete(c.entries, old.key)
		c.totalBytes -= int64(len(old.data))
	}
}

func (c *thumbCache) getHash(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hashes == nil {
		return "", false
	}
	el, ok := c.hashes[key]
	if !ok {
		return "", false
	}
	c.hashOrder.MoveToFront(el)
	return el.Value.(hashCacheEntry).hash, true
}

func (c *thumbCache) putHash(key, hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	if el, ok := c.hashes[key]; ok {
		el.Value = hashCacheEntry{key: key, hash: hash}
		c.hashOrder.MoveToFront(el)
	} else {
		el := c.hashOrder.PushFront(hashCacheEntry{key: key, hash: hash})
		c.hashes[key] = el
	}
	for c.hashOrder.Len() > maxHashCacheEntries && c.hashOrder.Len() > 0 {
		back := c.hashOrder.Back()
		c.hashOrder.Remove(back)
		old := back.Value.(hashCacheEntry)
		delete(c.hashes, old.key)
	}
}

func (c *thumbCache) getSize(key string) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sizes == nil {
		return 0, false
	}
	el, ok := c.sizes[key]
	if !ok {
		return 0, false
	}
	c.sizeOrder.MoveToFront(el)
	return el.Value.(sizeCacheEntry).size, true
}

func (c *thumbCache) putSize(key string, size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	if el, ok := c.sizes[key]; ok {
		el.Value = sizeCacheEntry{key: key, size: size}
		c.sizeOrder.MoveToFront(el)
	} else {
		el := c.sizeOrder.PushFront(sizeCacheEntry{key: key, size: size})
		c.sizes[key] = el
	}
	for c.sizeOrder.Len() > maxHashCacheEntries && c.sizeOrder.Len() > 0 {
		back := c.sizeOrder.Back()
		c.sizeOrder.Remove(back)
		old := back.Value.(sizeCacheEntry)
		delete(c.sizes, old.key)
	}
}

func (c *thumbCache) deleteMeta(blobKey, coverHash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if blobKey != "" {
		if el, ok := c.hashes[blobKey]; ok {
			c.hashOrder.Remove(el)
			delete(c.hashes, blobKey)
		}
		if el, ok := c.sizes[blobKey]; ok {
			c.sizeOrder.Remove(el)
			delete(c.sizes, blobKey)
		}
	}
	if coverHash != "" && c.entries != nil {
		for _, bw := range thumbWidthBuckets {
			tk := coverHash + ":w" + strconv.Itoa(bw)
			if el, ok := c.entries[tk]; ok {
				prev := el.Value.(thumbEntry)
				c.order.Remove(el)
				delete(c.entries, tk)
				c.totalBytes -= int64(len(prev.data))
			}
		}
	}
}

// evictCoverCache clears cached metadata and local SSD thumbnails for a deleted/replaced cover.
func (s *Service) evictCoverCache(coverKey, coverHash string) {
	s.thumbs.deleteMeta(coverKey, coverHash)
	if coverHash != "" && s.thumbDir != "" && len(coverHash) >= 2 {
		dir := filepath.Join(s.thumbDir, coverHash[:2])
		matches, err := filepath.Glob(filepath.Join(dir, coverHash+"-*"))
		if err == nil {
			for _, m := range matches {
				_ = os.Remove(m)
			}
		}
	}
}

// CoverSize resolves and caches the byte size of a cover object via BlobStore.Stat.
func (s *Service) CoverSize(ctx context.Context, blobKey string) (int64, error) {
	if blobKey == "" {
		return 0, apperr.NotFound("book has no cover")
	}
	if sz, ok := s.thumbs.getSize(blobKey); ok {
		return sz, nil
	}
	v, err, _ := s.thumbs.sf.Do("size:"+blobKey, func() (any, error) {
		if sz, ok := s.thumbs.getSize(blobKey); ok {
			return sz, nil
		}
		info, err := s.blobs.Stat(ctx, blobKey)
		if err != nil {
			if errors.Is(err, blobstore.ErrNotExist) || errors.Is(err, os.ErrNotExist) {
				return int64(0), apperr.NotFound("book has no cover")
			}
			return int64(0), err
		}
		s.thumbs.putSize(blobKey, info.Size)
		return info.Size, nil
	})
	if err != nil {
		return 0, err
	}
	return v.(int64), nil
}

type coverHashData struct {
	hash string
	raw  []byte // non-nil when this call (or its singleflight leader) already read the file
}

func (s *Service) resolveCoverHashData(ctx context.Context, storedHash, blobKey string) (coverHashData, error) {
	if storedHash != "" {
		return coverHashData{hash: storedHash}, nil
	}
	if h, ok := s.thumbs.getHash(blobKey); ok {
		return coverHashData{hash: h}, nil
	}
	v, err, _ := s.thumbs.sf.Do("hash:"+blobKey, func() (any, error) {
		if h, ok := s.thumbs.getHash(blobKey); ok {
			return coverHashData{hash: h}, nil
		}
		workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		raw, err := s.readBoundedCoverBlob(workCtx, blobKey)
		if err != nil {
			return nil, err
		}
		h := shortCoverDigest(raw)
		s.thumbs.putHash(blobKey, h)
		s.thumbs.putSize(blobKey, int64(len(raw)))
		return coverHashData{hash: h, raw: raw}, nil
	})
	if err != nil {
		return coverHashData{}, err
	}
	return v.(coverHashData), nil
}

func shortCoverDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

func (s *Service) readBoundedCoverBlob(ctx context.Context, blobKey string) ([]byte, error) {
	rc, _, err := s.blobs.Open(ctx, blobKey)
	if err != nil {
		if errors.Is(err, blobstore.ErrNotExist) || errors.Is(err, os.ErrNotExist) {
			return nil, apperr.NotFound("book has no cover")
		}
		return nil, err
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, maxCoverBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxCoverBytes {
		return nil, apperr.New(http.StatusUnprocessableEntity, "image-too-large", "cover file exceeds thumbnail size limit")
	}
	return raw, nil
}

func (s *Service) diskThumbCandidates(coverHash string, bucket int) [2]struct {
	path string
	mime string
	name string
} {
	dir := filepath.Join(s.thumbDir, coverHash[:2])
	prefix := coverHash + "-w" + strconv.Itoa(bucket)
	return [2]struct {
		path string
		mime string
		name string
	}{
		{path: filepath.Join(dir, prefix+".jpg"), mime: "image/jpeg", name: "cover.jpg"},
		{path: filepath.Join(dir, prefix+".png"), mime: "image/png", name: "cover.png"},
	}
}

func (s *Service) diskOrigThumbPath(coverHash, origName string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(origName), "."))
	if ext == "" {
		ext = "jpg"
	}
	return filepath.Join(s.thumbDir, coverHash[:2], coverHash+"-orig."+ext)
}

func (s *Service) loadDiskThumb(coverHash, thumbKey string, bucket int, origFile File, cacheOriginalOnDisk bool) (thumbEntry, bool) {
	if s.thumbDir == "" || len(coverHash) < 2 {
		return thumbEntry{}, false
	}
	for _, cand := range s.diskThumbCandidates(coverHash, bucket) {
		data, err := readBoundedLocalFile(cand.path, maxCoverBytes)
		if err == nil && len(data) > 0 {
			return thumbEntry{
				key:  thumbKey,
				data: data,
				mime: cand.mime,
				name: cand.name,
			}, true
		}
	}
	if cacheOriginalOnDisk {
		origPath := s.diskOrigThumbPath(coverHash, origFile.Name)
		if data, err := readBoundedLocalFile(origPath, maxCoverBytes); err == nil && len(data) > 0 {
			return thumbEntry{
				key:         thumbKey,
				useOriginal: true,
				data:        data,
				mime:        origFile.MIME,
				name:        origFile.Name,
			}, true
		}
	}
	return thumbEntry{}, false
}

func (s *Service) writeDiskThumb(coverHash string, bucket int, ent thumbEntry, origFile File, cacheOriginalOnDisk bool) {
	if s.thumbDir == "" || len(coverHash) < 2 || len(ent.data) == 0 {
		return
	}
	var dst string
	if ent.useOriginal {
		if !cacheOriginalOnDisk {
			return
		}
		dst = s.diskOrigThumbPath(coverHash, origFile.Name)
	} else {
		ext := "jpg"
		if ent.mime == "image/png" {
			ext = "png"
		}
		dst = filepath.Join(s.thumbDir, coverHash[:2], coverHash+"-w"+strconv.Itoa(bucket)+"."+ext)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".part-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o640); err != nil {
		return
	}
	if _, err := tmp.Write(ent.data); err != nil {
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return
	}
	keep = true
}

func readBoundedLocalFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, err
	}
	return data, nil
}

func (s *Service) renderCoverThumbnail(ctx context.Context, key, blobKey string, preloadedRaw []byte, bucket int, origFile File, keepOriginalBytes bool) (thumbEntry, error) {
	if err := ctx.Err(); err != nil {
		return thumbEntry{}, err
	}
	raw := preloadedRaw
	if raw == nil {
		var err error
		raw, err = s.readBoundedCoverBlob(ctx, blobKey)
		if err != nil {
			return thumbEntry{}, err
		}
	}
	origFallback := func() thumbEntry {
		ent := thumbEntry{key: key, useOriginal: true}
		if keepOriginalBytes {
			ent.data = raw
			ent.mime = origFile.MIME
			ent.name = origFile.Name
		}
		return ent
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		// Corrupted or unsupported image headers degrade gracefully to the stored original bytes.
		return origFallback(), nil
	}
	if cfg.Width > maxThumbSrcDim || cfg.Height > maxThumbSrcDim ||
		int64(cfg.Width)*int64(cfg.Height) > maxThumbSrcPixels {
		return thumbEntry{}, apperr.New(http.StatusUnprocessableEntity, "image-too-large", "cover image dimensions exceed thumbnail safety limit")
	}
	if cfg.Width <= bucket {
		// Never upscale small covers; reuse the stored original directly.
		return origFallback(), nil
	}
	if err := ctx.Err(); err != nil {
		return thumbEntry{}, err
	}
	release, err := acquireThumbDecodeSlot(ctx)
	if err != nil {
		return thumbEntry{}, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return thumbEntry{}, err
	}

	srcImg, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return origFallback(), nil
	}
	if err := ctx.Err(); err != nil {
		return thumbEntry{}, err
	}

	dstW := bucket
	dstH := max(1, int((int64(cfg.Height)*int64(dstW)+int64(cfg.Width)/2)/int64(cfg.Width)))
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	xdraw.BiLinear.Scale(dst, dst.Bounds(), srcImg, srcImg.Bounds(), xdraw.Src, nil)
	if err := ctx.Err(); err != nil {
		return thumbEntry{}, err
	}

	var buf bytes.Buffer
	var outMIME, outName string
	if format == "jpeg" || isImageOpaque(srcImg) {
		if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil {
			return thumbEntry{}, err
		}
		outMIME = "image/jpeg"
		outName = "cover.jpg"
	} else {
		if err := png.Encode(&buf, dst); err != nil {
			return thumbEntry{}, err
		}
		outMIME = "image/png"
		outName = "cover.png"
	}

	data := buf.Bytes()
	return thumbEntry{
		key:  key,
		data: data,
		mime: outMIME,
		name: outName,
	}, nil
}

func isImageOpaque(img image.Image) bool {
	if o, ok := img.(interface{ Opaque() bool }); ok {
		return o.Opaque()
	}
	return false
}

// CoverRepresentation resolves the original cover file or a safely resized bucketed thumbnail
// when requestedWidth is non-nil. Resized thumbnails are persisted in local SSD thumbs/ (plus
// an in-memory LRU) so shelf scrolling never repeats remote S3/Worker fetches. Returns distinct
// ETags per representation so conditional requests never confuse thumbnails with originals.
func (s *Service) CoverRepresentation(ctx context.Context, hash string, requestedWidth *int) (CoverResult, error) {
	var bucket int
	if requestedWidth != nil {
		var err error
		bucket, err = BucketThumbWidth(*requestedWidth)
		if err != nil {
			return CoverResult{}, err
		}
	}

	origFile, storedHash, err := s.loadWorkCoverMeta(ctx, hash)
	if err != nil {
		return CoverResult{}, err
	}

	coverData, err := s.resolveCoverHashData(ctx, storedHash, origFile.BlobKey)
	if err != nil {
		return CoverResult{}, err
	}
	coverHash := coverData.hash
	if bucket == 0 {
		return CoverResult{
			File:      origFile,
			CoverHash: coverHash,
			ETag:      coverHash,
		}, nil
	}

	isRemote := s.IsRemoteStorage()
	thumbKey := coverHash + ":w" + strconv.Itoa(bucket)
	if ent, ok := s.thumbs.getThumb(thumbKey); ok {
		return thumbResult(origFile, coverHash, bucket, ent), nil
	}
	if ent, ok := s.loadDiskThumb(coverHash, thumbKey, bucket, origFile, isRemote); ok {
		s.thumbs.putThumb(ent)
		return thumbResult(origFile, coverHash, bucket, ent), nil
	}
	if err := ctx.Err(); err != nil {
		return CoverResult{}, err
	}

	ch := s.thumbs.sf.DoChan(thumbKey, func() (any, error) {
		if ent, ok := s.thumbs.getThumb(thumbKey); ok {
			return ent, nil
		}
		if ent, ok := s.loadDiskThumb(coverHash, thumbKey, bucket, origFile, isRemote); ok {
			s.thumbs.putThumb(ent)
			return ent, nil
		}
		workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		ent, err := s.renderCoverThumbnail(workCtx, thumbKey, origFile.BlobKey, coverData.raw, bucket, origFile, isRemote)
		if err != nil {
			return nil, err
		}
		s.writeDiskThumb(coverHash, bucket, ent, origFile, isRemote)
		s.thumbs.putThumb(ent)
		return ent, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return CoverResult{}, res.Err
		}
		return thumbResult(origFile, coverHash, bucket, res.Val.(thumbEntry)), nil
	case <-ctx.Done():
		return CoverResult{}, ctx.Err()
	}
}

func thumbResult(origFile File, coverHash string, bucket int, ent thumbEntry) CoverResult {
	if ent.useOriginal {
		if len(ent.data) > 0 {
			f := origFile
			f.Size = int64(len(ent.data))
			return CoverResult{
				File:      f,
				Data:      ent.data,
				CoverHash: coverHash,
				ETag:      coverHash,
			}
		}
		return CoverResult{
			File:      origFile,
			CoverHash: coverHash,
			ETag:      coverHash,
		}
	}
	return CoverResult{
		File: File{
			Name:     ent.name,
			MIME:     ent.mime,
			Size:     int64(len(ent.data)),
			Modified: origFile.Modified,
		},
		Data:      ent.data,
		CoverHash: coverHash,
		ETag:      coverHash + "-w" + strconv.Itoa(bucket),
	}
}
