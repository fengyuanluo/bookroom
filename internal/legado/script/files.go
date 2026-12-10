package script

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"golang.org/x/net/html/charset"
)

const (
	archiveTempFolder  = "ArchiveTemp"
	maxArchiveBytes    = 64 << 20
	maxArchiveEntries  = 4096
	maxSourceFileRoot  = 8 << 20   // 8 MiB per source
	maxGlobalFileRoot  = 128 << 20 // 128 MiB global across sources
	maxHexArchiveChars = 128 << 20
)

var (
	errFileSandboxDisabled = fmt.Errorf("%w: local file APIs require a configured file root", ErrScriptUnsupported)
	errIllegalPath         = errors.New("illegal file path")
	errFileQuotaExceeded   = fmt.Errorf("%w: script file root quota exceeded", ErrScriptFailed)
	fileSuffixPattern      = regexp.MustCompile(`^[a-zA-Z0-9]+$`)
)

// FileQuota tracks per-source and global disk usage under a script FileRoot.
type FileQuota struct {
	mu          sync.Mutex
	total       int64
	bySrc       map[string]int64
	bucketLocks map[string]*sync.Mutex
}

var (
	sharedFileQuotasMu sync.Mutex
	sharedFileQuotas   = make(map[string]*FileQuota)
)

// SharedFileQuota returns a process-shared FileQuota initialized by scanning fileRoot.
func SharedFileQuota(fileRoot string) *FileQuota {
	absRoot := normalizeQuotaRoot(fileRoot)
	if absRoot == "" {
		return NewFileQuota("")
	}
	sharedFileQuotasMu.Lock()
	if q, ok := sharedFileQuotas[absRoot]; ok {
		sharedFileQuotasMu.Unlock()
		return q
	}
	sharedFileQuotasMu.Unlock()

	q := NewFileQuota(absRoot)

	sharedFileQuotasMu.Lock()
	defer sharedFileQuotasMu.Unlock()
	if existing, ok := sharedFileQuotas[absRoot]; ok {
		return existing
	}
	sharedFileQuotas[absRoot] = q
	return q
}

// NewFileQuota creates a FileQuota initialized with existing disk usage in fileRoot.
func NewFileQuota(fileRoot string) *FileQuota {
	q := &FileQuota{
		bySrc:       make(map[string]int64),
		bucketLocks: make(map[string]*sync.Mutex),
	}
	absRoot := normalizeQuotaRoot(fileRoot)
	if absRoot == "" {
		return q
	}
	_ = filepath.WalkDir(absRoot, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		sz := info.Size()
		if sz <= 0 {
			return nil
		}
		rel, err := filepath.Rel(absRoot, p)
		if err != nil {
			return nil
		}
		bucket := ""
		if sep := strings.IndexRune(rel, filepath.Separator); sep >= 0 {
			bucket = rel[:sep]
		}
		q.total += sz
		if bucket != "" {
			q.bySrc[bucket] += sz
		}
		return nil
	})
	return q
}

func normalizeQuotaRoot(fileRoot string) string {
	trimmed := strings.TrimSpace(fileRoot)
	if trimmed == "" {
		return ""
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(trimmed)
}

func (q *FileQuota) lockBucket(bucket string) func() {
	if q == nil {
		return func() {}
	}
	q.mu.Lock()
	mu, ok := q.bucketLocks[bucket]
	if !ok {
		mu = &sync.Mutex{}
		q.bucketLocks[bucket] = mu
	}
	q.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (q *FileQuota) checkReserve(bucket string, addBytes int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.bySrc[bucket]+addBytes > maxSourceFileRoot {
		return fmt.Errorf("%w: per-source limit %d bytes", errFileQuotaExceeded, maxSourceFileRoot)
	}
	if q.total+addBytes > maxGlobalFileRoot {
		return fmt.Errorf("%w: global limit %d bytes", errFileQuotaExceeded, maxGlobalFileRoot)
	}
	q.bySrc[bucket] += addBytes
	q.total += addBytes
	return nil
}

func (q *FileQuota) release(bucket string, subBytes int64) {
	if subBytes <= 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.bySrc[bucket] = max(0, q.bySrc[bucket]-subBytes)
	q.total = max(0, q.total-subBytes)
}

type fileSandbox struct {
	root     string
	sourceID string
	bucket   string
	quota    *FileQuota
}

func newFileSandbox(fileRoot, sourceID string, quota *FileQuota) *fileSandbox {
	root := strings.TrimSpace(fileRoot)
	if root == "" {
		return &fileSandbox{}
	}
	if sourceID == "" {
		sourceID = "default"
	}
	sum := sha256.Sum256([]byte(sourceID))
	bucket := hex.EncodeToString(sum[:12])
	subRoot := filepath.Join(root, bucket)
	if abs, err := filepath.Abs(subRoot); err == nil {
		subRoot = abs
	}
	return &fileSandbox{
		root:     filepath.Clean(subRoot),
		sourceID: sourceID,
		bucket:   bucket,
		quota:    quota,
	}
}

func (s *fileSandbox) resolve(rel string) (string, error) {
	if s.root == "" {
		return "", errFileSandboxDisabled
	}
	trimmed := strings.TrimSpace(rel)
	nativeRel := filepath.FromSlash(trimmed)
	if filepath.IsAbs(trimmed) || filepath.IsAbs(nativeRel) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\") {
		return "", fmt.Errorf("%w: %s", errIllegalPath, rel)
	}
	cleaned := filepath.Clean(filepath.Join(s.root, nativeRel))
	if cleaned != s.root && !strings.HasPrefix(cleaned, s.root+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s", errIllegalPath, rel)
	}
	real, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		real = s.resolveExistingAncestor(cleaned)
	}
	if real != s.root && !strings.HasPrefix(real, s.root+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s", errIllegalPath, rel)
	}
	return cleaned, nil
}

func (s *fileSandbox) resolveExistingAncestor(target string) string {
	probe := filepath.Dir(target)
	missing := filepath.Base(target)
	for probe != target {
		resolved, err := filepath.EvalSymlinks(probe)
		if err == nil {
			return filepath.Clean(filepath.Join(resolved, missing))
		}
		missing = filepath.Join(filepath.Base(probe), missing)
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	return target
}

func (s *fileSandbox) relative(abs string) string {
	rel, err := filepath.Rel(s.root, abs)
	if err != nil {
		return ""
	}
	if rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

func (s *fileSandbox) readBytes(rel string) ([]byte, bool, error) {
	abs, err := s.resolve(rel)
	if err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (s *fileSandbox) readText(rel, charsetName string) (string, error) {
	data, ok, err := s.readBytes(rel)
	if err != nil || !ok {
		return "", err
	}
	return decodeDetected(data, charsetName)
}

func decodeDetected(data []byte, charsetName string) (string, error) {
	if strings.TrimSpace(charsetName) == "" {
		_, name, _ := charset.DetermineEncoding(data, "")
		charsetName = name
	}
	return decodeCharset(data, charsetName)
}

func (s *fileSandbox) write(rel string, data []byte) (string, error) {
	unlock := s.quota.lockBucket(s.bucket)
	defer unlock()
	return s.writeLocked(rel, data)
}

func (s *fileSandbox) writeLocked(rel string, data []byte) (string, error) {
	abs, err := s.resolve(rel)
	if err != nil {
		return "", err
	}
	var prevSize int64
	if info, err := os.Stat(abs); err == nil && !info.IsDir() {
		prevSize = info.Size()
	}
	delta := int64(len(data)) - prevSize
	if s.quota != nil && delta > 0 {
		if err := s.quota.checkReserve(s.bucket, delta); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		if s.quota != nil && delta > 0 {
			s.quota.release(s.bucket, delta)
		}
		return "", err
	}
	if err := os.WriteFile(abs, data, 0o600); err != nil {
		if s.quota != nil && delta > 0 {
			s.quota.release(s.bucket, delta)
		}
		if prevSize == 0 {
			_ = os.Remove(abs)
		}
		return "", err
	}
	if s.quota != nil && delta < 0 {
		s.quota.release(s.bucket, -delta)
	}
	return s.relative(abs), nil
}

func (s *fileSandbox) delete(rel string) (bool, error) {
	unlock := s.quota.lockBucket(s.bucket)
	defer unlock()
	return s.deleteLocked(rel)
}

func (s *fileSandbox) deleteLocked(rel string) (bool, error) {
	abs, err := s.resolve(rel)
	if err != nil {
		return false, err
	}
	if abs == s.root {
		return false, fmt.Errorf("%w: %s", errIllegalPath, rel)
	}
	if info, err := os.Lstat(abs); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(abs); err != nil {
			return false, err
		}
		return true, nil
	}
	var removedBytes int64
	_ = filepath.WalkDir(abs, func(_ string, d os.DirEntry, walkErr error) error {
		if walkErr == nil && !d.IsDir() && d.Type()&os.ModeSymlink == 0 {
			if info, err := d.Info(); err == nil {
				removedBytes += info.Size()
			}
		}
		return nil
	})
	if err := os.RemoveAll(abs); err != nil {
		return false, err
	}
	if s.quota != nil {
		s.quota.release(s.bucket, removedBytes)
	}
	return true, nil
}

func (s *fileSandbox) unzip(rel string) (string, error) {
	unlock := s.quota.lockBucket(s.bucket)
	defer unlock()

	abs, err := s.resolve(rel)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}
	if len(reader.File) > maxArchiveEntries {
		return "", fmt.Errorf("archive has too many entries: %d", len(reader.File))
	}
	destRel := path.Join(archiveTempFolder, md5Encode16(filepath.Base(abs)))
	dest, err := s.resolve(destRel)
	if err != nil {
		return "", err
	}
	_, _ = s.deleteLocked(destRel)
	var total int64
	cleanupPartial := func() {
		_, _ = s.deleteLocked(destRel)
	}
	for _, entry := range reader.File {
		if entry.FileInfo().Mode()&os.ModeSymlink != 0 {
			cleanupPartial()
			return "", fmt.Errorf("%w: symlink in archive %s", errIllegalPath, entry.Name)
		}
		target, err := s.resolve(path.Join(destRel, entry.Name))
		if err != nil {
			cleanupPartial()
			return "", err
		}
		if target != dest && !strings.HasPrefix(target, dest+string(filepath.Separator)) {
			cleanupPartial()
			return "", fmt.Errorf("%w: %s", errIllegalPath, entry.Name)
		}
		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o750); err != nil {
				cleanupPartial()
				return "", err
			}
			continue
		}
		content, err := readZipEntry(entry, maxArchiveBytes-total)
		if err != nil {
			cleanupPartial()
			return "", err
		}
		total += int64(len(content))
		if _, err := s.writeLocked(path.Join(destRel, entry.Name), content); err != nil {
			cleanupPartial()
			return "", err
		}
	}
	return destRel, nil
}

func readZipEntry(entry *zip.File, limit int64) ([]byte, error) {
	rc, err := entry.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	content, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > limit {
		return nil, fmt.Errorf("archive content exceeds %d bytes", maxArchiveBytes)
	}
	return content, nil
}

func zipEntryContent(data []byte, name string) ([]byte, bool, error) {
	return zipEntryContentWithLimit(data, name, maxArchiveBytes)
}

func zipEntryContentWithLimit(data []byte, name string, limit int64) ([]byte, bool, error) {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, false, err
	}
	if len(reader.File) > maxArchiveEntries {
		return nil, false, fmt.Errorf("archive exceeds %d entries", maxArchiveEntries)
	}
	for _, entry := range reader.File {
		if entry.Name != name {
			continue
		}
		content, err := readZipEntry(entry, limit)
		if err != nil {
			return nil, false, err
		}
		return content, true, nil
	}
	return nil, false, nil
}

func (s *fileSandbox) txtInFolder(rel string) (string, error) {
	unlock := s.quota.lockBucket(s.bucket)
	defer unlock()

	abs, err := s.resolve(rel)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(abs, entry.Name()))
		if err != nil {
			return "", err
		}
		text, err := decodeDetected(data, "")
		if err != nil {
			return "", err
		}
		parts = append(parts, text)
	}
	if abs != s.root {
		_, _ = s.deleteLocked(rel)
	}
	return strings.Join(parts, "\n"), nil
}

func urlSuffix(raw string) string {
	target := parseCustomURL(raw).URL
	if i := strings.LastIndex(target, "/"); i >= 0 {
		target = target[i+1:]
	}
	if i := strings.IndexAny(target, "?#"); i >= 0 {
		target = target[:i]
	}
	suffix := ""
	if i := strings.LastIndex(target, "."); i >= 0 {
		suffix = target[i+1:]
	}
	if len(suffix) > 5 || !fileSuffixPattern.MatchString(suffix) {
		return "ext"
	}
	return suffix
}
