package serial

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"bookroom/internal/library"
)

const (
	// compressedChapterPrefix marks gzip-compressed payloads stored in
	// serial_chapters.clean_xhtml and serial_import_drafts.content_zstd.
	compressedChapterPrefix = "BRGZ:"
	serialChaptersBatchSize = 200
	draftTTL                = 24 * time.Hour
)

// IsCompressedChapterPayload reports whether raw begins with the BRGZ: header.
func IsCompressedChapterPayload(raw []byte) bool {
	return bytes.HasPrefix(raw, []byte(compressedChapterPrefix))
}

// CompressChapterPayload gzip-compresses raw with a BRGZ: prefix whenever
// compression reduces size (or already starts with BRGZ:).
func CompressChapterPayload(raw []byte) []byte {
	if len(raw) < 64 || IsCompressedChapterPayload(raw) {
		return raw
	}
	var buf bytes.Buffer
	buf.WriteString(compressedChapterPrefix)
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return raw
	}
	if err := zw.Close(); err != nil {
		return raw
	}
	if buf.Len() >= len(raw) {
		return raw
	}
	return buf.Bytes()
}

// DecompressChapterPayload transparently inflates BRGZ:-prefixed chapter data
// while passing historical plaintext XHTML through unchanged.
func DecompressChapterPayload(raw []byte) ([]byte, error) {
	if !IsCompressedChapterPayload(raw) {
		return raw, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw[len(compressedChapterPrefix):]))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	out, err := io.ReadAll(io.LimitReader(zr, int64(MaxChapterBytes*4)+1))
	if err != nil {
		return nil, err
	}
	if int64(len(out)) > int64(MaxChapterBytes*4) {
		return nil, fmt.Errorf("serial: decompressed chapter exceeds safety cap")
	}
	return out, nil
}

// CompressChapterStrings compresses a UTF-8 chapter body via CompressChapterPayload.
func CompressChapterStrings(content string) []byte {
	return CompressChapterPayload([]byte(content))
}

// IsCompressibleTextExt keeps txt/md/fb2 aligned with hotcache.
func isHotCacheTextExt(ext string) bool {
	return library.IsCompressibleTextMIME("text/" + strings.ToLower(strings.TrimPrefix(ext, ".")))
}

// LoadDraftChapters purges expired (>24h) drafts and loads cached chapter drafts
// for (sourceID, bookURL) keyed by 0-based chapter index.
func (s *Service) LoadDraftChapters(ctx context.Context, sourceID, bookURL string) (map[int]ChapterInput, error) {
	if s == nil || s.st == nil || sourceID == "" || bookURL == "" {
		return nil, nil
	}
	now := time.Now().UnixMilli()
	cutoff := now - draftTTL.Milliseconds()
	_, _ = s.st.W.ExecContext(ctx, `DELETE FROM serial_import_drafts WHERE updated_at < ?`, cutoff)

	rows, err := s.st.R.QueryContext(ctx, `
SELECT chapter_idx, chapter_url, title, content_zstd
FROM serial_import_drafts
WHERE source_id = ? AND book_url = ? AND updated_at >= ?
ORDER BY chapter_idx ASC`, sourceID, bookURL, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[int]ChapterInput{}
	for rows.Next() {
		var idx int
		var chURL, title string
		var blob []byte
		if err := rows.Scan(&idx, &chURL, &title, &blob); err != nil {
			return nil, err
		}
		plain, derr := DecompressChapterPayload(blob)
		if derr != nil {
			continue
		}
		out[idx] = ChapterInput{
			Index:   idx,
			Title:   title,
			URL:     chURL,
			Content: string(plain),
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// SaveDraftChapterBatch persists a batch of fetched chapters so interrupted
// imports can resume without re-fetching completed chapters.
func (s *Service) SaveDraftChapterBatch(ctx context.Context, sourceID, bookURL string, chapters []ChapterInput) error {
	if s == nil || s.st == nil || sourceID == "" || bookURL == "" || len(chapters) == 0 {
		return nil
	}
	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO serial_import_drafts (source_id, book_url, chapter_idx, chapter_url, title, content_zstd, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(source_id, book_url, chapter_idx) DO UPDATE SET
  chapter_url = excluded.chapter_url,
  title = excluded.title,
  content_zstd = excluded.content_zstd,
  updated_at = excluded.updated_at`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := time.Now().UnixMilli()
	for _, ch := range chapters {
		if _, err := stmt.ExecContext(ctx, sourceID, bookURL, ch.Index, ch.URL, ch.Title, CompressChapterPayload([]byte(ch.Content)), now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteDraftChapters cleans up chapter import drafts after a successful ingest.
func (s *Service) DeleteDraftChapters(ctx context.Context, sourceID, bookURL string) error {
	if s == nil || s.st == nil || sourceID == "" || bookURL == "" {
		return nil
	}
	_, err := s.st.W.ExecContext(ctx, `DELETE FROM serial_import_drafts WHERE source_id = ? AND book_url = ?`, sourceID, bookURL)
	return err
}

// ExistingSerialMatch describes an already-ingested serial work matching (source_id, book_url).
type ExistingSerialMatch struct {
	WorkID       string
	BookHash     string
	Format       string
	ChapterCount int
	Title        string
	Author       string
}

// FindSerialBySourceBook checks serial_sources for an active ingested serial matching (sourceID, bookURL).
func (s *Service) FindSerialBySourceBook(ctx context.Context, sourceID, bookURL string) (*ExistingSerialMatch, error) {
	if s == nil || s.st == nil || sourceID == "" || bookURL == "" {
		return nil, nil
	}
	var m ExistingSerialMatch
	var authorsJSON string
	err := s.st.R.QueryRowContext(ctx, `
SELECT ss.work_id, w.primary_hash, lb.format, ss.chapter_count, w.title, w.authors
FROM serial_sources ss
JOIN works w ON w.id = ss.work_id
JOIN library_books lb ON lb.hash = w.primary_hash AND lb.superseded_at IS NULL
WHERE ss.source_id = ? AND ss.book_url = ?
ORDER BY ss.last_updated_at DESC
LIMIT 1`, sourceID, bookURL).Scan(&m.WorkID, &m.BookHash, &m.Format, &m.ChapterCount, &m.Title, &authorsJSON)
	if err != nil {
		return nil, nil
	}
	var authors []string
	if err := json.Unmarshal([]byte(authorsJSON), &authors); err == nil {
		m.Author = strings.Join(authors, ", ")
	}
	return &m, nil
}

// EnsureSerialUserProjection attaches an already-ingested serial work to userID/shelf without re-fetching chapters.
func (s *Service) EnsureSerialUserProjection(ctx context.Context, m *ExistingSerialMatch, userID, shelf string) (IngestResult, error) {
	if m == nil {
		return IngestResult{}, fmt.Errorf("serial: nil match")
	}
	identifier := StableIdentifier(m.WorkID)
	metaHash := ComputeMetaHash(m.Title, m.Author, identifier)
	if userID != "" {
		tx, err := s.st.W.BeginTx(ctx, nil)
		if err != nil {
			return IngestResult{}, err
		}
		defer func() { _ = tx.Rollback() }()
		now := time.Now().UnixMilli()
		var groupID, groupName any
		var groupUpdatedAt any
		if shelf != "" {
			gidSum := md5.Sum([]byte(shelf))
			groupID = hex.EncodeToString(gidSum[:])[:8]
			groupName = shelf
			groupUpdatedAt = now
		}
		origName := sanitizeFileName(m.Title) + "." + strings.ToLower(m.Format)
		if _, err := tx.ExecContext(ctx, `
INSERT INTO books (
  user_id, book_hash, meta_hash, format, title, original_filename, author,
  group_id, group_name, group_updated_at, created_at, updated_at, synced_at, deleted_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
ON CONFLICT(user_id, book_hash) DO UPDATE SET
  meta_hash = excluded.meta_hash,
  format = excluded.format,
  title = excluded.title,
  author = excluded.author,
  group_id = COALESCE(excluded.group_id, books.group_id),
  group_name = COALESCE(excluded.group_name, books.group_name),
  group_updated_at = COALESCE(excluded.group_updated_at, books.group_updated_at),
  updated_at = excluded.updated_at,
  synced_at = excluded.synced_at,
  deleted_at = NULL`,
			userID, m.BookHash, metaHash, m.Format, m.Title, origName, m.Author,
			groupID, groupName, groupUpdatedAt, now, now, now); err != nil {
			return IngestResult{}, err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO user_work_states (
  user_id, work_id, group_name, group_updated_at, reading_status, reading_status_updated_at,
  progress, progress_book_hash, last_read_at, updated_at
) VALUES (?, ?, ?, ?, '', 0, NULL, NULL, NULL, ?)
ON CONFLICT (user_id, work_id) DO UPDATE SET
  group_name = CASE WHEN excluded.group_name != '' THEN excluded.group_name ELSE user_work_states.group_name END,
  group_updated_at = CASE WHEN excluded.group_name != '' THEN excluded.group_updated_at ELSE user_work_states.group_updated_at END,
  updated_at = excluded.updated_at`,
			userID, m.WorkID, shelf, groupUpdatedAtValue(shelf, now), now); err != nil {
			return IngestResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return IngestResult{}, err
		}
	}
	return IngestResult{
		WorkID:       m.WorkID,
		Hash:         m.BookHash,
		MetaHash:     metaHash,
		Format:       m.Format,
		ChapterCount: m.ChapterCount,
		AddedCount:   0,
		IsSerial:     true,
	}, nil
}
