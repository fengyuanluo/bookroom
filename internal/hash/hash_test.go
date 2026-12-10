package hash_test

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"bookroom/internal/hash"
	"bookroom/internal/model"
)

func TestPartialMD5SmallAndLargeFiles(t *testing.T) {
	// Small file (< 1 KiB): PartialMD5 equals full MD5.
	small := []byte("hello-bookroom-partial-md5")
	got, err := hash.PartialMD5(bytes.NewReader(small), int64(len(small)))
	require.NoError(t, err)
	wantSum := md5.Sum(small)
	require.Equal(t, hex.EncodeToString(wantSum[:]), got)
	require.True(t, hash.IsValidBookHash(got))

	// Large file (> 16 KiB): verifies sparse sampling offsets (0, 1024, 4096, 16384).
	large := bytes.Repeat([]byte("A"), 20000)
	h1, err := hash.PartialMD5(bytes.NewReader(large), int64(len(large)))
	require.NoError(t, err)

	// Mutating unsampled region (offset 2500, between 2048 and 4096) does NOT change PartialMD5.
	largeSame := append([]byte(nil), large...)
	largeSame[2500] = 'Z'
	h2, err := hash.PartialMD5(bytes.NewReader(largeSame), int64(len(largeSame)))
	require.NoError(t, err)
	require.Equal(t, h1, h2)

	// Mutating sampled offset 4096 MUST change PartialMD5.
	largeDiff := append([]byte(nil), large...)
	largeDiff[4096] = 'Z'
	h3, err := hash.PartialMD5(bytes.NewReader(largeDiff), int64(len(largeDiff)))
	require.NoError(t, err)
	require.NotEqual(t, h1, h3)

	// File helper parity + error guards.
	p := filepath.Join(t.TempDir(), "sample.epub")
	require.NoError(t, os.WriteFile(p, small, 0o644))
	fh, sz, err := hash.PartialMD5File(p)
	require.NoError(t, err)
	require.Equal(t, int64(len(small)), sz)
	require.Equal(t, got, fh)

	_, err = hash.PartialMD5(nil, 10)
	require.Error(t, err)
	_, err = hash.PartialMD5(bytes.NewReader(small), -1)
	require.Error(t, err)
}

func TestValidatorsAndFormatPriority(t *testing.T) {
	require.True(t, hash.IsValidBookHash("0123456789abcdef0123456789abcdef"))
	require.False(t, hash.IsValidBookHash("0123456789ABCDEF0123456789abcdef"))
	require.False(t, hash.IsValidBookHash("short"))

	require.True(t, hash.IsValidWorkID("wk_0123456789abcdef0123456789abcdef"))
	require.False(t, hash.IsValidWorkID("0123456789abcdef0123456789abcdef"))
	require.False(t, hash.IsValidWorkID("wk_short"))

	require.Less(t, hash.FormatPriority(model.BookFormatEPUB), hash.FormatPriority(model.BookFormatTXT))
	require.Less(t, hash.FormatPriority(model.BookFormatPDF), hash.FormatPriority(model.BookFormatTXT))
}
