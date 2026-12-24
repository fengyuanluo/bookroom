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
	"strconv"
	"sync"
	"time"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"golang.org/x/sync/singleflight"

	"bookroom/internal/apperr"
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

// CoverResult describes the resolved cover image (original file on disk or resized in-memory thumbnail)
// together with its canonical content digest and representation-specific ETag.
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

	sf singleflight.Group
}

type hashCacheEntry struct {
	path string
	hash string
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

func (c *thumbCache) getHash(path string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hashes == nil {
		return "", false
	}
	el, ok := c.hashes[path]
	if !ok {
		return "", false
	}
	c.hashOrder.MoveToFront(el)
	return el.Value.(hashCacheEntry).hash, true
}

func (c *thumbCache) putHash(path, hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	if el, ok := c.hashes[path]; ok {
		el.Value = hashCacheEntry{path: path, hash: hash}
		c.hashOrder.MoveToFront(el)
	} else {
		el := c.hashOrder.PushFront(hashCacheEntry{path: path, hash: hash})
		c.hashes[path] = el
	}
	for c.hashOrder.Len() > maxHashCacheEntries && c.hashOrder.Len() > 0 {
		back := c.hashOrder.Back()
		c.hashOrder.Remove(back)
		old := back.Value.(hashCacheEntry)
		delete(c.hashes, old.path)
	}
}

type coverHashData struct {
	hash string
	raw  []byte // non-nil when this call (or its singleflight leader) already read the file
}

func (s *Service) resolveCoverHashData(storedHash, coverPath string) (coverHashData, error) {
	if storedHash != "" {
		return coverHashData{hash: storedHash}, nil
	}
	if h, ok := s.thumbs.getHash(coverPath); ok {
		return coverHashData{hash: h}, nil
	}
	v, err, _ := s.thumbs.sf.Do("hash:"+coverPath, func() (any, error) {
		if h, ok := s.thumbs.getHash(coverPath); ok {
			return coverHashData{hash: h}, nil
		}
		raw, err := readBoundedCoverFile(coverPath)
		if err != nil {
			return nil, err
		}
		h := shortCoverDigest(raw)
		s.thumbs.putHash(coverPath, h)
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

func readBoundedCoverFile(coverPath string) ([]byte, error) {
	fh, err := os.Open(coverPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, apperr.NotFound("book has no cover")
		}
		return nil, err
	}
	defer fh.Close()
	raw, err := io.ReadAll(io.LimitReader(fh, maxCoverBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxCoverBytes {
		return nil, apperr.New(http.StatusUnprocessableEntity, "image-too-large", "cover file exceeds thumbnail size limit")
	}
	return raw, nil
}

func renderCoverThumbnail(ctx context.Context, key, coverPath string, preloadedRaw []byte, bucket int) (thumbEntry, error) {
	if err := ctx.Err(); err != nil {
		return thumbEntry{}, err
	}
	raw := preloadedRaw
	if raw == nil {
		var err error
		raw, err = readBoundedCoverFile(coverPath)
		if err != nil {
			return thumbEntry{}, err
		}
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		// Corrupted or unsupported image headers degrade gracefully to the stored original bytes.
		return thumbEntry{key: key, useOriginal: true}, nil
	}
	if cfg.Width > maxThumbSrcDim || cfg.Height > maxThumbSrcDim ||
		int64(cfg.Width)*int64(cfg.Height) > maxThumbSrcPixels {
		return thumbEntry{}, apperr.New(http.StatusUnprocessableEntity, "image-too-large", "cover image dimensions exceed thumbnail safety limit")
	}
	if cfg.Width <= bucket {
		// Never upscale small covers; reuse the stored original directly.
		return thumbEntry{key: key, useOriginal: true}, nil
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
		return thumbEntry{key: key, useOriginal: true}, nil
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
// when requestedWidth is non-nil. Returns distinct ETags per representation so conditional requests
// never confuse resized thumbnails with full-resolution covers.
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

	coverData, err := s.resolveCoverHashData(storedHash, origFile.Path)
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

	thumbKey := coverHash + ":w" + strconv.Itoa(bucket)
	if ent, ok := s.thumbs.getThumb(thumbKey); ok {
		return thumbResult(origFile, coverHash, bucket, ent), nil
	}
	if err := ctx.Err(); err != nil {
		return CoverResult{}, err
	}

	ch := s.thumbs.sf.DoChan(thumbKey, func() (any, error) {
		if ent, ok := s.thumbs.getThumb(thumbKey); ok {
			return ent, nil
		}
		workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		ent, err := renderCoverThumbnail(workCtx, thumbKey, origFile.Path, coverData.raw, bucket)
		if err != nil {
			return nil, err
		}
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
