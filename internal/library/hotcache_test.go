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
	"time"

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

func TestHotCacheStoreAndResolveSingleflightNoPanic(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	srcDir := filepath.Join(t.TempDir(), "src")
	require.NoError(t, os.MkdirAll(srcDir, 0o750))

	payload := strings.Repeat("Singleflight concurrency test payload.\n", 2000)
	h := testHash("sf-race")
	p := filepath.Join(srcDir, "sf.txt")
	require.NoError(t, os.WriteFile(p, []byte(payload), 0o640))

	hc, err := NewHotCache(cacheDir, int64(len(payload))*4)
	require.NoError(t, err)

	// Hammer StoreFromLocalFile and Resolve concurrently on the same hash;
	// previously Resolve panicked with "interface {} is nil, not library.resolved".
	for round := 0; round < 20; round++ {
		hc.Delete(h)
		var wg sync.WaitGroup
		wg.Add(5)
		go func() {
			defer wg.Done()
			hc.StoreFromLocalFile(h, p, int64(len(payload)), true)
		}()
		for range 4 {
			go func() {
				defer wg.Done()
				sp, _, _, _, rerr := hc.Resolve(ctx, h, p, int64(len(payload)), true)
				require.NoError(t, rerr)
				require.NotEmpty(t, sp)
			}()
		}
		wg.Wait()
	}

	// Verify defensive fallback when a singleflight entry returns nil (non-hotCacheResolved).
	hNil := testHash("sf-nil")
	release := make(chan struct{})
	started := make(chan struct{})
	go func() {
		_, _, _ = hc.sf.Do(hNil, func() (any, error) {
			close(started)
			<-release
			return nil, nil
		})
	}()
	<-started
	resCh := make(chan struct {
		sp     string
		cached bool
		err    error
	}, 1)
	joining := make(chan struct{})
	go func() {
		close(joining)
		sp, _, _, cached, rerr := hc.Resolve(ctx, hNil, p, int64(len(payload)), false)
		resCh <- struct {
			sp     string
			cached bool
			err    error
		}{sp: sp, cached: cached, err: rerr}
	}()
	<-joining
	// Give the follower goroutine time to enter hc.sf.DoChan(hNil, ...) before
	// releasing the leader so it reliably joins the nil-returning flight.
	time.Sleep(100 * time.Millisecond)
	close(release)
	got := <-resCh
	require.NoError(t, got.err)
	require.False(t, got.cached)
	require.Equal(t, p, got.sp)
}

func TestHotCacheUnpinDoesNotDeleteLiveRepopulatedFile(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	srcDir := filepath.Join(t.TempDir(), "src")
	require.NoError(t, os.MkdirAll(srcDir, 0o750))

	payload := strings.Repeat("Repopulated hotcache file.\n", 100)
	h := testHash("pin-repop")
	p := filepath.Join(srcDir, "p.txt")
	require.NoError(t, os.WriteFile(p, []byte(payload), 0o640))

	hc, err := NewHotCache(cacheDir, int64(len(payload))*10)
	require.NoError(t, err)

	_, _, _, cached, err := hc.Resolve(ctx, h, p, int64(len(payload)), true)
	require.NoError(t, err)
	require.True(t, cached)

	// Pin ent1 (simulating in-flight ResolveOpen / ensureGzipSidecar).
	hc.mu.Lock()
	el1 := hc.entries[h]
	require.NotNil(t, el1)
	ent1 := el1.Value.(*hotCacheEntry)
	pb1, pg1 := hc.pinLocked(ent1)
	hc.mu.Unlock()

	// Evict/Delete ent1 while pinned -> ent1.evicted=true, files stay on disk for now.
	hc.Delete(h)
	require.True(t, ent1.evicted)
	binPath, gzPath := hc.entryPaths(h)
	_, err = os.Stat(binPath)
	require.NoError(t, err)

	// Repopulate h at the exact same deterministic binPath/gzPath (ent2).
	_, _, _, cached2, err := hc.Resolve(ctx, h, p, int64(len(payload)), true)
	require.NoError(t, err)
	require.True(t, cached2)

	// Unpinning the old evicted ent1 MUST NOT delete live ent2's files!
	hc.unpin(ent1, pb1, pg1)
	_, err = os.Stat(binPath)
	require.NoError(t, err, "unpin of evicted entry deleted live repopulated .bin")
	_, err = os.Stat(gzPath)
	require.NoError(t, err, "unpin of evicted entry deleted live repopulated .gz")
	require.Greater(t, hc.TotalBytes(), int64(0))

	// ResolveOpen must still serve from the live cached entry.
	opened, err := hc.ResolveOpen(ctx, h, p, int64(len(payload)), true, true)
	require.NoError(t, err)
	require.True(t, opened.Cached)
	require.NoError(t, opened.File.Close())

	// Normal case: pin -> delete (no repopulation) -> unpin DOES clean up disk files.
	hc.mu.Lock()
	el2 := hc.entries[h]
	ent2 := el2.Value.(*hotCacheEntry)
	pb2, pg2 := hc.pinLocked(ent2)
	hc.mu.Unlock()
	hc.Delete(h)
	_, err = os.Stat(binPath)
	require.NoError(t, err, "pinned entry file should remain until unpin")
	hc.unpin(ent2, pb2, pg2)
	_, err = os.Stat(binPath)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(gzPath)
	require.ErrorIs(t, err, os.ErrNotExist)
}
