// Package blobstore provides a clean, leaf object-storage abstraction supporting
// local filesystem storage ("local") and S3-compatible object storage ("s3").
package blobstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"
)

// Backend identifies the active blob storage driver.
type Backend string

const (
	BackendLocal Backend = "local"
	BackendS3    Backend = "s3"
)

// ErrNotExist is returned when an object does not exist in storage.
// It wraps os.ErrNotExist so errors.Is(err, os.ErrNotExist) also matches.
var ErrNotExist = fmt.Errorf("blobstore: object %w", os.ErrNotExist)

// ErrAlreadyExists is returned by Put when PutOptions.NoClobber is true and the target key already exists.
// It wraps os.ErrExist so errors.Is(err, os.ErrExist) also matches.
var ErrAlreadyExists = fmt.Errorf("blobstore: object %w", os.ErrExist)

// ErrStallTimeout is returned when an S3 upload or download makes no progress for the idle stall timeout.
var ErrStallTimeout = errors.New("blobstore: s3 transfer stalled")

// PutOptions controls object upload behavior.
type PutOptions struct {
	ContentType string

	// Local-only placement hints (ignored by S3Store):
	MoveSource     bool // attempt atomic os.Rename from localPath in PutFromFile
	HardlinkSource bool // attempt os.Link from localPath when source is not a symlink

	// NoClobber leaves an already-present object untouched: Put returns ErrAlreadyExists
	// and PutFromFile returns (false, nil) when the destination object already exists.
	NoClobber bool
}

// ObjectInfo holds metadata returned by Open and Stat.
type ObjectInfo struct {
	Size        int64
	ETag        string
	ContentType string
	ModTime     time.Time
}

// PresignGetOptions controls client-facing presigned GET URL generation.
type PresignGetOptions struct {
	TTL                time.Duration // <= 0 uses the store's configured default TTL
	ContentType        string        // sets response-content-type when non-empty
	ContentDisposition string        // sets response-content-disposition when non-empty
	CacheControl       string        // sets response-cache-control when non-empty
}

// Store is the unified object-storage contract for books, covers, and per-user sync objects.
// Keys are always clean relative slash paths matching the existing on-disk layout under DATA_DIR.
type Store interface {
	Backend() Backend
	LocalPath(key string) (string, bool)
	Put(ctx context.Context, key string, r io.Reader, size int64, opts PutOptions) error
	PutFromFile(ctx context.Context, key, localPath string, opts PutOptions) (created bool, err error)
	Open(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
	Stat(ctx context.Context, key string) (ObjectInfo, error)
	Delete(ctx context.Context, key string) error
	DeletePrefix(ctx context.Context, prefix string) error
	PresignGet(ctx context.Context, key string, opts PresignGetOptions) (url string, ok bool, err error)
}

// CleanKey validates and normalizes a relative slash-separated blob key.
// It rejects empty keys, leading/trailing slashes, backslashes, control characters,
// empty segments, and "." / ".." traversal segments.
func CleanKey(key string) (string, error) {
	if key == "" {
		return "", errors.New("blobstore: empty key")
	}
	if strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") {
		return "", fmt.Errorf("blobstore: key %q must be relative without leading or trailing slash", key)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c == '\\' || c < 0x20 || c == 0x7f {
			return "", fmt.Errorf("blobstore: key %q contains forbidden character", key)
		}
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("blobstore: key %q contains invalid path segment", key)
		}
	}
	return key, nil
}

// CleanPrefix validates a non-empty relative key prefix (trailing slash allowed and trimmed).
func CleanPrefix(prefix string) (string, error) {
	trimmed := strings.TrimRight(prefix, "/")
	if trimmed == "" {
		return "", errors.New("blobstore: empty prefix")
	}
	return CleanKey(trimmed)
}

// BookKey returns the canonical 1:1 storage key for a library book file:
// library/<hash[:2]>/<hash>/<fileName>.
func BookKey(hash, fileName string) string {
	if len(hash) < 2 {
		return path.Join("library", hash, fileName)
	}
	return "library/" + hash[:2] + "/" + hash + "/" + fileName
}

// CoverKey returns the canonical 1:1 storage key for a work cover image:
// covers/<coverFile[:2]>/<coverFile>.
func CoverKey(coverFile string) string {
	if len(coverFile) < 2 {
		return "covers/" + coverFile
	}
	return "covers/" + coverFile[:2] + "/" + coverFile
}

// ObjectKey returns the canonical 1:1 storage key for a per-user Readest sync object,
// matching the existing DATA_DIR/objects/<userID>/<sha256[:2]>/<sha256> on-disk layout.
func ObjectKey(userID, key string) string {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return "objects/" + userID + "/" + h[:2] + "/" + h
}

// UserObjectsPrefix returns the storage prefix owning all per-user Readest sync objects.
func UserObjectsPrefix(userID string) string {
	return "objects/" + userID + "/"
}

const maxDispositionNameBytes = 180

// FormatAttachmentDisposition formats an RFC 6266 + RFC 5987 Content-Disposition attachment header.
// Control characters and path separators are scrubbed, overly long filenames are safely truncated
// while preserving extension (keeping well within S3 / Worker query override limits), and non-ASCII
// filenames emit both an ASCII fallback `filename="..."` and `filename*=UTF-8”...`.
func FormatAttachmentDisposition(name string) string {
	clean := sanitizeDispositionFilename(name)
	clean = truncateUTF8Filename(clean, maxDispositionNameBytes)
	if isSafeQuotedASCII(clean) {
		return `attachment; filename="` + clean + `"`
	}
	fallback := asciiFallbackFilename(clean)
	return `attachment; filename="` + fallback + `"; filename*=UTF-8''` + encodeRFC5987(clean)
}

func sanitizeDispositionFilename(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f {
			continue
		}
		if c == '/' || c == '\\' {
			b.WriteByte('_')
			continue
		}
		b.WriteByte(c)
	}
	s := strings.TrimSpace(b.String())
	if s == "" || s == "." || s == ".." {
		return "download"
	}
	return s
}

func truncateUTF8Filename(name string, maxBytes int) string {
	if len(name) <= maxBytes {
		return name
	}
	ext := path.Ext(name)
	if len(ext) > 16 || len(ext) >= maxBytes {
		ext = ""
	}
	base := name[:len(name)-len(ext)]
	budget := maxBytes - len(ext)
	var b strings.Builder
	for _, r := range base {
		rl := len(string(r))
		if b.Len()+rl > budget {
			break
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		out = "download"
	}
	return out + ext
}

func isSafeQuotedASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

func asciiFallbackFilename(name string) string {
	ext := path.Ext(name)
	if !isSafeQuotedASCII(ext) || len(ext) > 16 {
		ext = ""
	}
	base := name[:len(name)-len(ext)]
	var b strings.Builder
	hasAlnum := false
	lastUnderscore := false
	for i := 0; i < len(base); i++ {
		c := base[i]
		if c >= 0x20 && c <= 0x7e && c != '"' && c != '\\' && c != ';' {
			b.WriteByte(c)
			lastUnderscore = (c == '_')
			if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
				hasAlnum = true
			}
		} else if b.Len() == 0 || !lastUnderscore {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	out := strings.Trim(b.String(), " ._")
	if !hasAlnum || out == "" {
		out = "download"
	}
	return out + ext
}

func encodeRFC5987(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s) * 2)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isRFC5987AttrChar(c) {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0F])
		}
	}
	return b.String()
}

func isRFC5987AttrChar(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '!', '#', '$', '&', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}
