package httpapi_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bookroom/internal/api"
	"bookroom/internal/proxy"
	"bookroom/internal/testutil"
)

// regression: INV-2.1 — Readest signed Storage.Put (kindBook) must verify partialMD5, size, and full_sha256
// against existing library books instead of discarding uploaded bytes and returning 200.
func TestStoragePutBookEnforcesPartialMD5AndFullSHA256(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()

	prefix := bytes.Repeat([]byte("Z"), 2048)
	bytesA := append(append([]byte{}, prefix...), bytes.Repeat([]byte("1"), 952)...)
	bytesCollidingSameSize := append(append([]byte{}, prefix...), bytes.Repeat([]byte("2"), 952)...)
	bytesCollidingDiffSize := append(append([]byte{}, prefix...), bytes.Repeat([]byte("3"), 1540)...)
	bytesDifferentHash := append(bytes.Repeat([]byte("Y"), 2048), bytes.Repeat([]byte("1"), 952)...)

	fileA := testutil.WriteFile(t, dir, "a.txt", bytesA)
	var bA api.Book
	e.expect(e.upload(e.admin, fileA), 201, &bA)

	_, bob := e.user("bob")

	signUpload := func(tok string, fileName string, size int64) string {
		var res struct {
			UploadURL string `json:"uploadUrl"`
		}
		e.expect(e.call("POST", "/api/storage/upload", tok, map[string]any{
			"fileName": fileName,
			"fileSize": size,
		}), 200, &res)
		idx := strings.Index(res.UploadURL, "/api/storage/objects/")
		require.NotEqual(t, -1, idx)
		return res.UploadURL[idx:]
	}

	key := fmtBookKey(bA.Hash, "book.txt")

	// 1. Exact identical bytes -> 200 OK.
	u1 := signUpload(bob, key, int64(len(bytesA)))
	e.expect(e.call("PUT", u1, "", bytesA), 200, nil)

	// 2. Same partialMD5 and same size, different tail bytes -> 409 ReadestError.
	u2 := signUpload(bob, key, int64(len(bytesCollidingSameSize)))
	var errSameSize api.ReadestError
	e.expect(e.call("PUT", u2, "", bytesCollidingSameSize), 409, &errSameSize)
	assert.Contains(t, errSameSize.Error, "collision")

	// 3. Same partialMD5 and different size -> 409 ReadestError.
	u3 := signUpload(bob, key, int64(len(bytesCollidingDiffSize)))
	var errDiffSize api.ReadestError
	e.expect(e.call("PUT", u3, "", bytesCollidingDiffSize), 409, &errDiffSize)
	assert.Contains(t, errDiffSize.Error, "collision")

	// 4. Bytes whose partialMD5 differs from key hash -> 400 Bad Request ReadestError.
	u4 := signUpload(bob, key, int64(len(bytesDifferentHash)))
	var errBadHash api.ReadestError
	e.expect(e.call("PUT", u4, "", bytesDifferentHash), 400, &errBadHash)
	assert.Contains(t, errBadHash.Error, "bookHash")

	// 5. Legacy row with empty full_sha256 gets backfilled on valid put and rejects collision with 409.
	_, err := e.deps.Store.W.Exec("UPDATE library_books SET full_sha256 = '' WHERE hash = ?", bA.Hash)
	require.NoError(t, err)
	u5 := signUpload(bob, key, int64(len(bytesCollidingSameSize)))
	var errBackfill api.ReadestError
	e.expect(e.call("PUT", u5, "", bytesCollidingSameSize), 409, &errBackfill)
	assert.Contains(t, errBackfill.Error, "collision")
	lb, err := e.deps.Store.Q.GetLibraryBook(t.Context(), bA.Hash)
	require.NoError(t, err)
	wantSum := sha256.Sum256(bytesA)
	assert.Equal(t, hex.EncodeToString(wantSum[:]), lb.FullSha256)
}

// regression: INV-2.1 — POST /api/v1/books/import with expectedHash must still fetch and verify
// full_sha256/size against the existing library file so partialMD5 collisions fail with 409 Conflict.
func TestImportBookExpectedHashEnforcesFullSHA256(t *testing.T) {
	prefix := bytes.Repeat([]byte("M"), 2048)
	bytesA := append(append([]byte{}, prefix...), bytes.Repeat([]byte("A"), 952)...)
	bytesCollidingSameSize := append(append([]byte{}, prefix...), bytes.Repeat([]byte("B"), 952)...)
	bytesCollidingDiffSize := append(append([]byte{}, prefix...), bytes.Repeat([]byte("C"), 1540)...)
	bytesDifferentHash := append(bytes.Repeat([]byte("N"), 2048), bytes.Repeat([]byte("A"), 952)...)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		switch r.URL.Path {
		case "/a.txt":
			_, _ = w.Write(bytesA)
		case "/colliding-same.txt":
			_, _ = w.Write(bytesCollidingSameSize)
		case "/colliding-diff.txt":
			_, _ = w.Write(bytesCollidingDiffSize)
		case "/wrong-hash.txt":
			_, _ = w.Write(bytesDifferentHash)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	e := newEnv(t, envOptions{proxy: proxy.NewForTest(false, []string{"127.0.0.1"})})
	dir := t.TempDir()
	fileA := testutil.WriteFile(t, dir, "a.txt", bytesA)
	var bA api.Book
	e.expect(e.upload(e.admin, fileA), 201, &bA)

	_, bob := e.user("bob")

	// 1. Colliding same-size stream with expectedHash -> 409 Conflict Problem.
	var probSame api.Problem
	e.expect(e.call("POST", "/api/v1/books/import", bob, map[string]any{
		"url":          srv.URL + "/colliding-same.txt",
		"expectedHash": bA.Hash,
	}), 409, &probSame)
	assert.Equal(t, "/problems/conflict", probSame.Type)
	assert.Equal(t, int32(1), hits.Load())

	// 2. Colliding different-size stream with expectedHash -> 409 Conflict Problem.
	var probDiff api.Problem
	e.expect(e.call("POST", "/api/v1/books/import", bob, map[string]any{
		"url":          srv.URL + "/colliding-diff.txt",
		"expectedHash": bA.Hash,
	}), 409, &probDiff)
	assert.Equal(t, "/problems/conflict", probDiff.Type)

	// 3. Non-matching partialMD5 stream with expectedHash -> 400 Bad Request Problem.
	var probBad api.Problem
	e.expect(e.call("POST", "/api/v1/books/import", bob, map[string]any{
		"url":          srv.URL + "/wrong-hash.txt",
		"expectedHash": bA.Hash,
	}), 400, &probBad)
	assert.Equal(t, "/problems/bad-request", probBad.Type)

	// 4. Genuine matching bytes -> 200 OK binding bob cleanly.
	var imported api.Book
	e.expect(e.call("POST", "/api/v1/books/import", bob, map[string]any{
		"url":          srv.URL + "/a.txt",
		"expectedHash": bA.Hash,
		"shelf":        "归档",
	}), 200, &imported)
	assert.Equal(t, bA.Hash, imported.Hash)
	require.NotNil(t, imported.State.Shelf)
	assert.Equal(t, "归档", *imported.State.Shelf)
}

func fmtBookKey(hash, name string) string {
	return "Readest/Books/" + hash + "/" + name
}
