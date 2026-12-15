package library

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"

	sdkhash "bookroom/internal/hash"
)

// PartialMD5 is the book identity KOReader (util.partialMD5), Readest (utils/md5.ts) and BookRoom share.
// Delegated to bookroom-sdk/hash.PartialMD5 so all ecosystem components remain byte-for-byte identical.
func PartialMD5(r io.ReaderAt, size int64) (string, error) {
	return sdkhash.PartialMD5(r, size)
}

// PartialMD5File hashes a file on disk.
func PartialMD5File(path string) (string, int64, error) {
	return sdkhash.PartialMD5File(path)
}

// sha256File computes the full lowercase hex SHA-256 digest of the file at path.
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// IsHash reports whether s looks like a partial MD5 (32 lowercase hex characters).
func IsHash(s string) bool {
	return sdkhash.IsValidBookHash(s)
}

// IsWorkID reports whether s matches `^wk_[0-9a-f]{32}$`.
func IsWorkID(s string) bool {
	return sdkhash.IsValidWorkID(s)
}

// NewWorkID generates a fresh runtime work identifier (`wk_` + 32 lowercase random hex chars).
func NewWorkID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "wk_" + hex.EncodeToString(b[:]), nil
}
