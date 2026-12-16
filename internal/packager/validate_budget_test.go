package packager

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// F-18/B-20 regression: a directly uploaded CBZ must obey the same declared-size
// and compression-ratio budgets as the archive-extraction path. Before the fix a
// ~300MiB/306KiB CBZ was accepted into the shared library.
func TestValidateCBZRejectsCompressionBomb(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("page001.jpg")
	require.NoError(t, err)
	_, err = w.Write(make([]byte, 32<<20)) // zeros: ratio >> 100
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.Less(t, buf.Len(), 1<<20)
	require.Error(t, ValidateBookBytes(buf.Bytes(), CBZ))
}

// Declared sizes in the central directory are what downstream readers allocate
// against, so lying headers must be rejected without decompressing anything.
func TestValidateZipRejectsDeclaredOversizeEntries(t *testing.T) {
	build := func() []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create("page001.jpg")
		_, _ = w.Write([]byte("small"))
		require.NoError(t, zw.Close())
		return buf.Bytes()
	}
	patchDeclared := func(data []byte, uncompressed uint32) []byte {
		out := bytes.Clone(data)
		// Local header: uncompressed size at offset 22.
		binary.LittleEndian.PutUint32(out[22:26], uncompressed)
		// Central directory header: uncompressed size at +24.
		idx := bytes.Index(out, []byte{'P', 'K', 1, 2})
		require.GreaterOrEqual(t, idx, 0)
		binary.LittleEndian.PutUint32(out[idx+24:idx+28], uncompressed)
		return out
	}
	// Single entry declaring >512MiB.
	require.Error(t, ValidateBookBytes(patchDeclared(build(), 600<<20), CBZ))
	// FBZ shares the ZIP budget.
	require.Error(t, ValidateBookBytes(patchDeclared(build(), 600<<20), FBZ))
}

func TestValidateZipRejectsSymlinkDuplicateAndTooManyEntries(t *testing.T) {
	// Symlink entry.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: "link.jpg", Method: zip.Store}
	hdr.SetMode(os.ModeSymlink | 0o777)
	w, err := zw.CreateHeader(hdr)
	require.NoError(t, err)
	_, _ = w.Write([]byte("/etc/passwd"))
	require.NoError(t, zw.Close())
	require.Error(t, ValidateBookBytes(buf.Bytes(), CBZ))

	// Duplicate entry names (reader-dependent which copy wins).
	buf.Reset()
	zw = zip.NewWriter(&buf)
	for range 2 {
		w, err := zw.Create("page001.jpg")
		require.NoError(t, err)
		_, _ = w.Write([]byte("x"))
	}
	require.NoError(t, zw.Close())
	require.Error(t, ValidateBookBytes(buf.Bytes(), CBZ))

	// Entry-count ceiling well below the old 100k.
	buf.Reset()
	zw = zip.NewWriter(&buf)
	for i := range MaxZipValidateEntries + 1 {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: "p" + itoa(i) + ".jpg", Method: zip.Store})
		require.NoError(t, err)
		_, _ = w.Write([]byte("x"))
	}
	require.NoError(t, zw.Close())
	require.Error(t, ValidateBookBytes(buf.Bytes(), CBZ))
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [12]byte
	pos := len(b)
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(b[pos:])
}

// A normal, moderately compressible CBZ/EPUB must still pass, and a cancelled
// context must abort validation.
func TestValidateZipAcceptsNormalArchiveAndHonoursContext(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("page001.jpg")
	_, _ = w.Write(bytes.Repeat([]byte("jpeg-ish page data "), 1024))
	require.NoError(t, zw.Close())
	require.NoError(t, ValidateBookBytes(buf.Bytes(), CBZ))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, ValidateBookReaderAtContext(ctx, bytes.NewReader(buf.Bytes()), int64(buf.Len()), CBZ), context.Canceled)
}

// F-20: streaming EPUB writer must be byte-identical to the slice writer so
// reproducible hashes/CFI spine paths do not drift.
func TestWriteReproducibleEPUBStreamMatchesSlice(t *testing.T) {
	chapters := make([]EPUBChapter, 5)
	for i := range chapters {
		x, _ := BuildChapterXHTML("章", "正文内容。")
		chapters[i] = EPUBChapter{Index: i, Title: "章", CleanXHTML: x}
	}
	meta := EPUBMeta{Identifier: "urn:test:stream", Title: "T", Author: "A"}
	var a, b bytes.Buffer
	require.NoError(t, WriteReproducibleEPUB(&a, meta, chapters))
	i := 0
	require.NoError(t, WriteReproducibleEPUBStream(context.Background(), &b, meta, func() (EPUBChapter, bool, error) {
		if i >= len(chapters) {
			return EPUBChapter{}, false, nil
		}
		ch := chapters[i]
		i++
		return ch, true, nil
	}))
	require.Equal(t, a.Bytes(), b.Bytes())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var c bytes.Buffer
	require.ErrorIs(t, WriteReproducibleEPUBStream(ctx, &c, meta, func() (EPUBChapter, bool, error) {
		return chapters[0], true, nil
	}), context.Canceled)
}
