package library

import (
	"compress/gzip"
	"context"
	"crypto/md5"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func testHash(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestHotCacheResolveGZSidecarAndLRU(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	srcDir := filepath.Join(t.TempDir(), "src")
	require.NoError(t, os.MkdirAll(srcDir, 0o750))

	payload1 := strings.Repeat("Hello BookRoom hotcache text line.\n", 200)
	h1 := testHash("book1")
	p1 := filepath.Join(srcDir, "b1.txt")
	require.NoError(t, os.WriteFile(p1, []byte(payload1), 0o640))

	// Budget holds b1 + gz, but evicts b1 once b2 arrives.
	hc, err := NewHotCache(cacheDir, int64(len(payload1))+1024)
	require.NoError(t, err)
	require.True(t, hc.Enabled())

	// Concurrent Resolve on miss shares one populate via singleflight.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sp, gp, gs, cached, rerr := hc.Resolve(ctx, h1, p1, int64(len(payload1)), true)
			require.NoError(t, rerr)
			require.True(t, cached)
			require.NotEqual(t, p1, sp)
			require.NotEmpty(t, gp)
			require.Greater(t, gs, int64(0))
			require.Less(t, gs, int64(len(payload1)))

			gzf, oerr := os.Open(gp)
			require.NoError(t, oerr)
			defer gzf.Close()
			zr, zerr := gzip.NewReader(gzf)
			require.NoError(t, zerr)
			plain, rerr2 := io.ReadAll(zr)
			require.NoError(t, rerr2)
			require.Equal(t, payload1, string(plain))
		}()
	}
	wg.Wait()

	// Oversized single file bypasses cache.
	hc.SetMaxFileBytes(100)
	spBypass, gpBypass, gsBypass, cachedBypass, err := hc.Resolve(ctx, testHash("big"), p1, int64(len(payload1)), true)
	require.NoError(t, err)
	require.False(t, cachedBypass)
	require.Equal(t, p1, spBypass)
	require.Empty(t, gpBypass)
	require.Zero(t, gsBypass)

	hc.SetMaxFileBytes(DefaultHotCacheMaxFileBytes)

	// Adding b2 evicts b1 when total exceeds maxBytes.
	payload2 := strings.Repeat("Second book content.\n", 300)
	h2 := testHash("book2")
	p2 := filepath.Join(srcDir, "b2.txt")
	require.NoError(t, os.WriteFile(p2, []byte(payload2), 0o640))

	_, _, _, cached2, err := hc.Resolve(ctx, h2, p2, int64(len(payload2)), true)
	require.NoError(t, err)
	require.True(t, cached2)
	require.LessOrEqual(t, hc.TotalBytes(), int64(len(payload1))+1024)

	bin1, gz1 := hc.entryPaths(h1)
	_, err = os.Stat(bin1)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(gz1)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Delete removes entry from disk.
	hc.Delete(h2)
	require.Zero(t, hc.TotalBytes())
	bin2, _ := hc.entryPaths(h2)
	_, err = os.Stat(bin2)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Disabled cache (maxBytes=0) always returns srcPath.
	disabled, err := NewHotCache(cacheDir, 0)
	require.NoError(t, err)
	require.False(t, disabled.Enabled())
	spDis, _, _, cachedDis, err := disabled.Resolve(ctx, h1, p1, int64(len(payload1)), true)
	require.NoError(t, err)
	require.False(t, cachedDis)
	require.Equal(t, p1, spDis)
}
