package library

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/model"
	"bookroom/internal/store/db"
)

func TestBucketThumbWidth(t *testing.T) {
	valid := []struct {
		in   int
		want int
	}{
		{1, 160},
		{160, 160},
		{161, 320},
		{320, 320},
		{321, 640},
		{640, 640},
		{1024, 640},
		{2048, 640},
	}
	for _, tc := range valid {
		got, err := BucketThumbWidth(tc.in)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, "width=%d", tc.in)
	}
	for _, bad := range []int{0, -1, -320, 2049, 99999} {
		_, err := BucketThumbWidth(bad)
		require.Error(t, err, "width=%d", bad)
	}
}

func TestThumbCacheBoundedLRU(t *testing.T) {
	var c thumbCache
	for i := range maxThumbCacheEntries + 64 {
		c.putThumb(thumbEntry{
			key:  fmt.Sprintf("k-%d", i),
			data: []byte("abc"),
			mime: "image/jpeg",
			name: "cover.jpg",
		})
	}
	assert.LessOrEqual(t, c.order.Len(), maxThumbCacheEntries)
	_, okOld := c.getThumb("k-0")
	assert.False(t, okOld, "oldest entry should be evicted")
	_, okNew := c.getThumb(fmt.Sprintf("k-%d", maxThumbCacheEntries+63))
	assert.True(t, okNew, "newest entry should remain cached")
}

func TestResolveCoverHashLegacyFallback(t *testing.T) {
	svc, st, _ := openTestLib(t)
	ctx := context.Background()

	// Seed a 500x750 PNG cover directly on disk for a work with empty w.CoverHash (simulating legacy row).
	img := image.NewNRGBA(image.Rect(0, 0, 500, 750))
	for y := range 750 {
		for x := range 500 {
			img.SetNRGBA(x, y, color.NRGBA{R: 40, G: 90, B: 180, A: 255})
		}
	}
	legacyName := "legacy-cover.png"
	covPath := svc.workCoverPath(legacyName)
	require.NoError(t, os.MkdirAll(filepath.Dir(covPath), 0o750))
	fh, err := os.Create(covPath)
	require.NoError(t, err)
	require.NoError(t, png.Encode(fh, img))
	require.NoError(t, fh.Close())
	raw, err := os.ReadFile(covPath)
	require.NoError(t, err)
	sum := sha256.Sum256(raw)
	wantHash := hex.EncodeToString(sum[:8])

	h := "0123456789abcdef0123456789abcdef"
	wid := "wk_" + h
	now := time.Now().UnixMilli()
	require.NoError(t, st.Tx(ctx, func(q *db.Queries) error {
		w := db.Work{
			ID: wid, PrimaryHash: h, Title: "Legacy", Authors: `["A"]`, Tags: `[]`,
			WorkType: string(model.WorkTypeUnknown), LockedFields: `[]`,
			CoverFile: legacyName, CoverHash: "", CreatedAt: now, UpdatedAt: now,
		}
		if err := q.InsertWork(ctx, insertWorkParams(&w)); err != nil {
			return err
		}
		return q.InsertLibraryBook(ctx, insertBookParams(&db.LibraryBook{
			Hash: h, WorkID: wid, Format: "EPUB", Size: 123,
			FileName: "a.epub", OriginalFilename: "a.epub", FilenameMd5: h,
			CreatedAt: now, UpdatedAt: now,
		}))
	}))

	orig, err := svc.CoverRepresentation(ctx, h, nil)
	require.NoError(t, err)
	assert.Equal(t, wantHash, orig.CoverHash)
	assert.Equal(t, wantHash, orig.ETag)

	w320 := 320
	thumb, err := svc.CoverRepresentation(ctx, h, &w320)
	require.NoError(t, err)
	assert.Equal(t, wantHash, thumb.CoverHash)
	assert.Equal(t, wantHash+"-w320", thumb.ETag)
	assert.NotEmpty(t, thumb.Data)
}
