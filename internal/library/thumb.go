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
	"bookroom/internal/store"
)

const (
	maxRequestedThumbWidth = 2048
	maxThumbSrcDim         = 8192
	maxThumbSrcPixels      = 25_000_000
	maxThumbCacheBytes     = 32 << 20
	maxThumbCacheEntries   = 1024
	maxHashCacheEntries    = 4096
)

var thumbWidthBuckets = [...]int{160, 320, 640}

// BucketThumbWidth validates and snaps a requested thumbnail width onto one of the
// bounded cache buckets (160, 320, 640) so arbitrary ?w= values cannot cause CPU/cache DoS.
func BucketThumbWidth(w int) (int, error) {
	if w < 1 || w > maxRequestedThumbWidth {
		return 0, apperr.BadRequest("thumbnail width w must be between 1 and 2048")
	}
	for _, bw := range thumbWidthBuckets {
		if w <= bw {
			return bw, nil
		}
	}
	return thumbWidthBuckets[len(thumbWidthBuckets)-1], nil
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

func (s *Service) resolveCoverHash(storedHash, coverPath string) (string, error) {
	if storedHash != "" {
		return storedHash, nil
	}
	if h, ok := s.thumbs.getHash(coverPath); ok {
		return h, nil
	}
	v, err, _ := s.thumbs.sf.Do("hash:"+coverPath, func() (any, error) {
		if h, ok := s.thumbs.getHash(coverPath); ok {
			return h, nil
		}
		raw, err := readBoundedCoverFile(coverPath)
		if err != nil {
			return "", err
		}
		h := shortCoverDigest(raw)
		s.thumbs.putHash(coverPath, h)
		return h, nil
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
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

func renderCoverThumbnail(key, coverPath string, bucket int) (thumbEntry, error) {
	raw, err := readBoundedCoverFile(coverPath)
	if err != nil {
		return thumbEntry{}, err
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		// Corrupted or unsupported image headers degrade gracefully to the stored original bytes.
		return thumbEntry{key: key, useOriginal: true}, nil
	}
	if cfg.Width > maxThumbSrcDim || cfg.Height > maxThumbSrcDim ||
		int64(cfg.Width) > maxThumbSrcPixels/int64(cfg.Height) {
		return thumbEntry{}, apperr.New(http.StatusUnprocessableEntity, "image-too-large", "cover image dimensions exceed thumbnail safety limit")
	}
	if cfg.Width <= bucket {
		// Never upscale small covers; reuse the stored original directly.
		return thumbEntry{key: key, useOriginal: true}, nil
	}

	srcImg, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return thumbEntry{key: key, useOriginal: true}, nil
	}

	dstW := bucket
	dstH := max(1, int((int64(cfg.Height)*int64(dstW)+int64(cfg.Width)/2)/int64(cfg.Width)))
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	xdraw.BiLinear.Scale(dst, dst.Bounds(), srcImg, srcImg.Bounds(), xdraw.Src, nil)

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

	row, err := s.st.Q.GetLibraryBookWithWork(ctx, hash)
	if store.IsNotFound(err) {
		return CoverResult{}, apperr.NotFound("no such book")
	}
	if err != nil {
		return CoverResult{}, err
	}
	w := row.Work
	if w.CoverFile == "" {
		return CoverResult{}, apperr.NotFound("book has no cover")
	}

	ext := strings.TrimPrefix(filepath.Ext(w.CoverFile), ".")
	coverPath := s.workCoverPath(w.CoverFile)
	origFile := File{
		Path:     coverPath,
		Name:     "cover." + ext,
		MIME:     coverMIME(w.CoverFile),
		Modified: time.UnixMilli(w.UpdatedAt),
	}

	coverHash, err := s.resolveCoverHash(w.CoverHash, coverPath)
	if err != nil {
		return CoverResult{}, err
	}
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

	v, err, _ := s.thumbs.sf.Do(thumbKey, func() (any, error) {
		if ent, ok := s.thumbs.getThumb(thumbKey); ok {
			return ent, nil
		}
		ent, err := renderCoverThumbnail(thumbKey, coverPath, bucket)
		if err != nil {
			return nil, err
		}
		s.thumbs.putThumb(ent)
		return ent, nil
	})
	if err != nil {
		return CoverResult{}, err
	}
	return thumbResult(origFile, coverHash, bucket, v.(thumbEntry)), nil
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
