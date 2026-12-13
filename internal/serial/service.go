// Package serial manages reproducible EPUB3 serial ingestion, immutable per-chapter
// XHTML caching (serial_chapters), crash-safe FUSE-first writes, and transactional
// user progress/annotation migration across versions (book_versions).
//
// Format rule: incremental in-place serial updates are strictly EPUB3-only.
// Static TXT exports are one-shot snapshots and never create serial_sources rows.
package serial

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"bookroom/internal/hash"
	"bookroom/internal/legado"
	"bookroom/internal/packager"
	"bookroom/internal/searchrank"
	"bookroom/internal/store"
)

// ChapterInput represents one raw fetched chapter ready to be purified & packed.
type ChapterInput struct {
	Index   int
	Title   string
	URL     string
	Content string
}

// IngestInput configures a new EPUB3 serial or one-shot static TXT ingestion.
type IngestInput struct {
	UserID       string
	Shelf        string
	SourceID     string
	SourceScope  string
	BookURL      string
	TocURL       string
	Title        string
	Author       string
	Description  string
	Tags         []string
	CoverBytes   []byte
	CoverMIME    string
	Format       string // "epub" (default, serial-capable) or "txt" (one-shot static snapshot only)
	Chapters     []ChapterInput
	ReplaceRules []legado.ReplaceRule
}

// IngestResult summarizes the ingested or updated library work.
type IngestResult struct {
	WorkID       string `json:"workId"`
	Hash         string `json:"hash"`
	OldHash      string `json:"oldHash,omitempty"`
	MetaHash     string `json:"metaHash"`
	Format       string `json:"format"`
	ChapterCount int    `json:"chapterCount"`
	AddedCount   int    `json:"addedCount"`
	IsSerial     bool   `json:"isSerial"`
	FilePath     string `json:"-"`
}

// Service orchestrates crash-safe EPUB3 serial ingest, incremental updates, and static TXT snapshots.
type Service struct {
	st     *store.Store
	libDir string

	// TestHookFailBeforeCommit lets tests inject a simulated SQLite TX failure AFTER the
	// new EPUB3 has been fsync'd to FUSE/disk, verifying orphan-file cleanup.
	TestHookFailBeforeCommit func() error
}

// New creates a serial Service writing physical books under filepath.Join(dataDir, "library").
func New(st *store.Store, dataDir string) *Service {
	return &Service{
		st:     st,
		libDir: filepath.Join(dataDir, "library"),
	}
}

// StableIdentifier returns the fixed non-UUID dc:identifier used for Readest meta_hash invariance.
func StableIdentifier(workID string) string {
	return "urn:bookroom:serial:" + workID
}

// ComputeMetaHash matches Readest utils/book.ts getMetadataHash: md5(title|author|identifier).
func ComputeMetaHash(title, author, identifier string) string {
	sum := md5.Sum([]byte(strings.TrimSpace(title) + "|" + strings.TrimSpace(author) + "|" + strings.TrimSpace(identifier)))
	return hex.EncodeToString(sum[:])
}

func (s *Service) libraryFilePath(bookHash, ext string) string {
	return filepath.Join(s.libDir, bookHash[:2], bookHash, bookHash+"."+strings.ToLower(ext))
}

// IngestBook ingests a chapter-source book as either:
//   - EPUB3 (default): reproducible EPUB 3.2 with serial_sources + immutable serial_chapters cache.
//   - TXT: one-shot static UTF-8 snapshot (never creates serial_sources; IsSerial=false).
func (s *Service) IngestBook(ctx context.Context, in IngestInput) (IngestResult, error) {
	if strings.TrimSpace(in.Title) == "" {
		return IngestResult{}, errors.New("serial: title is required")
	}
	if len(in.Chapters) == 0 {
		return IngestResult{}, errors.New("serial: at least one chapter is required")
	}
	format := strings.ToUpper(strings.TrimSpace(in.Format))
	if format == "" {
		format = "EPUB"
	}
	if format != "EPUB" && format != "TXT" {
		return IngestResult{}, fmt.Errorf("serial: unsupported format %q (expected EPUB or TXT)", format)
	}

	workSeed := uuid.NewString()
	workIDSum := md5.Sum([]byte(workSeed))
	workID := "wk_" + hex.EncodeToString(workIDSum[:])
	identifier := StableIdentifier(workID)
	metaHash := ComputeMetaHash(in.Title, in.Author, identifier)

	var (
		fileBytes []byte
		ext       string
		cachedChs []cachedChapterRow
		isSerial  bool
	)

	if format == "TXT" {
		ext = "txt"
		txtChs := make([]packager.TXTChapter, 0, len(in.Chapters))
		for _, ch := range in.Chapters {
			cleanTitle := legado.ApplyReplaceRules(ch.Title, in.ReplaceRules, true, in.SourceScope)
			cleanText := legado.ApplyReplaceRules(ch.Content, in.ReplaceRules, false, in.SourceScope)
			txtChs = append(txtChs, packager.TXTChapter{Title: cleanTitle, Content: cleanText})
		}
		var buf bytes.Buffer
		if err := packager.WriteStaticTXT(&buf, packager.EPUBMeta{
			Title:       in.Title,
			Author:      in.Author,
			Description: in.Description,
		}, txtChs); err != nil {
			return IngestResult{}, err
		}
		fileBytes = buf.Bytes()
		isSerial = false
	} else {
		ext = "epub"
		isSerial = true
		epubChs := make([]packager.EPUBChapter, 0, len(in.Chapters))
		cachedChs = make([]cachedChapterRow, 0, len(in.Chapters))
		for i, ch := range in.Chapters {
			cleanTitle := legado.ApplyReplaceRules(ch.Title, in.ReplaceRules, true, in.SourceScope)
			cleanText := legado.ApplyReplaceRules(ch.Content, in.ReplaceRules, false, in.SourceScope)
			xhtml, sumHex := packager.BuildChapterXHTML(cleanTitle, cleanText)
			epubChs = append(epubChs, packager.EPUBChapter{Index: i, Title: cleanTitle, CleanXHTML: xhtml})
			cachedChs = append(cachedChs, cachedChapterRow{
				idx:         i,
				title:       cleanTitle,
				url:         ch.URL,
				cleanXHTML:  xhtml,
				contentHash: sumHex,
			})
		}
		var buf bytes.Buffer
		if err := packager.WriteReproducibleEPUB(&buf, packager.EPUBMeta{
			Identifier:  identifier,
			Title:       in.Title,
			Author:      in.Author,
			Description: in.Description,
			Language:    "zh-CN",
			Tags:        in.Tags,
			CoverBytes:  in.CoverBytes,
			CoverMIME:   in.CoverMIME,
		}, epubChs); err != nil {
			return IngestResult{}, err
		}
		fileBytes = buf.Bytes()
	}

	bookHash, fullSHA, dstPath, preExisting, err := s.writeAndSyncLibraryFile(fileBytes, ext)
	if err != nil {
		return IngestResult{}, err
	}

	now := time.Now().Unix()
	authorsJSON, _ := json.Marshal(nonEmptySlice(in.Author))
	tagsJSON, _ := json.Marshal(in.Tags)
	origName := sanitizeFileName(in.Title) + "." + ext
	fnMD5Sum := md5.Sum([]byte(origName))
	fnMD5 := hex.EncodeToString(fnMD5Sum[:])

	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		if !preExisting {
			_ = removeFileAndEmptyDir(dstPath)
		}
		return IngestResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			if !preExisting {
				_ = removeFileAndEmptyDir(dstPath)
			}
		}
	}()

	// Content-addressed dedupe: the exact same EPUB/TXT bytes (same partialMD5) may already
	// be owned by another work (e.g. a second user, or a duplicate re-import). Reusing that
	// work keeps library_books.hash unique instead of crashing on INSERT.
	var existingWorkID string
	lookupErr := tx.QueryRowContext(ctx, `SELECT work_id FROM library_books WHERE hash = ? LIMIT 1`, bookHash).Scan(&existingWorkID)
	reuseWork := false
	switch {
	case lookupErr == nil:
		reuseWork = true
		workID = existingWorkID
		var workTitle, workAuthorsJSON string
		if werr := tx.QueryRowContext(ctx, `SELECT title, authors FROM works WHERE id = ?`, workID).Scan(&workTitle, &workAuthorsJSON); werr != nil {
			return IngestResult{}, fmt.Errorf("serial: load reused work: %w", werr)
		}
		var workAuthors []string
		_ = json.Unmarshal([]byte(workAuthorsJSON), &workAuthors)
		metaHash = ComputeMetaHash(workTitle, strings.Join(workAuthors, ", "), StableIdentifier(workID))
		var one int
		if serr := tx.QueryRowContext(ctx, `SELECT 1 FROM serial_sources WHERE work_id = ? LIMIT 1`, workID).Scan(&one); serr == nil {
			isSerial = true
		} else if errors.Is(serr, sql.ErrNoRows) {
			isSerial = false
		} else {
			return IngestResult{}, fmt.Errorf("serial: check serial_sources: %w", serr)
		}
	case errors.Is(lookupErr, sql.ErrNoRows):
		// Fresh import, including a re-import after DELETE /api/v1/books/<hash>.
	default:
		return IngestResult{}, fmt.Errorf("serial: lookup library_book: %w", lookupErr)
	}

	if !reuseWork {
		_, err = tx.ExecContext(ctx, `
INSERT INTO works (
  id, primary_hash, title, authors, norm_title, norm_author, description, language, tags,
  work_type, metadata_source, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, 'zh-CN', ?, 'webnovel', ?, ?, ?)`,
			workID, bookHash, in.Title, string(authorsJSON), searchrank.Fold(in.Title), searchrank.Fold(in.Author),
			in.Description, string(tagsJSON), in.SourceID, now, now)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: insert work: %w", err)
		}

		_, err = tx.ExecContext(ctx, `
INSERT INTO library_books (
  hash, work_id, format, size, file_name, original_filename, filename_md5, full_sha256,
  added_by, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			bookHash, workID, format, int64(len(fileBytes)), bookHash+"."+ext, origName, fnMD5, fullSHA,
			nullableStr(in.UserID), now, now)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: insert library_book: %w", err)
		}
	}

	if in.UserID != "" {
		shelf := strings.TrimSpace(in.Shelf)
		var groupID, groupName any
		if shelf != "" {
			gsum := md5.Sum([]byte(shelf))
			groupID = hex.EncodeToString(gsum[:])[:7]
			groupName = shelf
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO books (
  user_id, book_hash, meta_hash, format, title, original_filename, author,
  group_id, group_name, created_at, updated_at, synced_at, deleted_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
ON CONFLICT(user_id, book_hash) DO UPDATE SET
  meta_hash = excluded.meta_hash,
  format = excluded.format,
  title = excluded.title,
  original_filename = excluded.original_filename,
  author = excluded.author,
  group_id = COALESCE(excluded.group_id, books.group_id),
  group_name = COALESCE(excluded.group_name, books.group_name),
  updated_at = excluded.updated_at,
  synced_at = excluded.synced_at,
  deleted_at = NULL`,
			in.UserID, bookHash, metaHash, format, in.Title, origName, in.Author,
			groupID, groupName, now, now, now)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: upsert user book: %w", err)
		}
	}

	if !reuseWork && isSerial {
		_, err = tx.ExecContext(ctx, `
INSERT INTO serial_sources (work_id, source_id, book_url, toc_url, chapter_count, last_checked_at, last_updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
			workID, in.SourceID, in.BookURL, in.TocURL, len(cachedChs), now, now)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: insert serial_sources: %w", err)
		}
		for _, ch := range cachedChs {
			_, err = tx.ExecContext(ctx, `
INSERT INTO serial_chapters (work_id, chapter_idx, title, chapter_url, clean_xhtml, content_hash)
VALUES (?, ?, ?, ?, ?, ?)`,
				workID, ch.idx, ch.title, ch.url, ch.cleanXHTML, ch.contentHash)
			if err != nil {
				return IngestResult{}, fmt.Errorf("serial: insert serial_chapter %d: %w", ch.idx, err)
			}
		}
	}

	if s.TestHookFailBeforeCommit != nil {
		if herr := s.TestHookFailBeforeCommit(); herr != nil {
			return IngestResult{}, herr
		}
	}
	if err := tx.Commit(); err != nil {
		return IngestResult{}, err
	}
	committed = true

	return IngestResult{
		WorkID:       workID,
		Hash:         bookHash,
		MetaHash:     metaHash,
		Format:       format,
		ChapterCount: len(in.Chapters),
		AddedCount:   len(in.Chapters),
		IsSerial:     isSerial,
		FilePath:     dstPath,
	}, nil
}

// AppendChapters incrementally updates an existing EPUB3 serial work:
//  1. Reuses verbatim cached clean_xhtml bytes from serial_chapters for indices 0..existingCount-1
//     (unaffected by later ReplaceRule changes so existing EPUB CFI annotations never drift).
//  2. Applies replaceRules ONLY to newly appended chapters.
//  3. Writes & fsyncs the new EPUB3 to FUSE/library BEFORE starting the SQLite transaction.
//  4. Atomically migrates books, book_configs, and book_notes from old_hash -> new_hash,
//     tombstones old_hash rows, records book_versions, and updates works.primary_hash.
//  5. On TX failure, immediately deletes the newly written orphan EPUB file.
func (s *Service) AppendChapters(
	ctx context.Context,
	workID string,
	newChapters []ChapterInput,
	replaceRules []legado.ReplaceRule,
	sourceScope string,
) (IngestResult, error) {
	if len(newChapters) == 0 {
		return IngestResult{}, errors.New("serial: no new chapters to append")
	}

	// Load existing work metadata & immutable cached chapters from local SQLite.
	var oldHash, title, authorsJSON, desc, tagsJSON, sourceID string
	var existingCount int
	err := s.st.R.QueryRowContext(ctx, `
SELECT w.primary_hash, w.title, w.authors, w.description, w.tags, s.source_id, s.chapter_count
FROM works w
JOIN serial_sources s ON s.work_id = w.id
WHERE w.id = ?`, workID).Scan(&oldHash, &title, &authorsJSON, &desc, &tagsJSON, &sourceID, &existingCount)
	if errors.Is(err, sql.ErrNoRows) {
		return IngestResult{}, errors.New("serial: work is not an EPUB3 serial")
	}
	if err != nil {
		return IngestResult{}, err
	}

	var authors, tags []string
	_ = json.Unmarshal([]byte(authorsJSON), &authors)
	_ = json.Unmarshal([]byte(tagsJSON), &tags)
	author := strings.Join(authors, ", ")

	rows, err := s.st.R.QueryContext(ctx, `
SELECT chapter_idx, title, chapter_url, clean_xhtml, content_hash
FROM serial_chapters WHERE work_id = ? ORDER BY chapter_idx ASC`, workID)
	if err != nil {
		return IngestResult{}, err
	}
	defer rows.Close()

	var allEPUBChapters []packager.EPUBChapter
	for rows.Next() {
		var r cachedChapterRow
		if err := rows.Scan(&r.idx, &r.title, &r.url, &r.cleanXHTML, &r.contentHash); err != nil {
			return IngestResult{}, err
		}
		// Reuse verbatim cached clean_xhtml bytes for old chapters!
		allEPUBChapters = append(allEPUBChapters, packager.EPUBChapter{
			Index:      r.idx,
			Title:      r.title,
			CleanXHTML: r.cleanXHTML,
		})
	}
	if err := rows.Err(); err != nil {
		return IngestResult{}, err
	}
	_ = rows.Close()

	baseIdx := len(allEPUBChapters)
	addedRows := make([]cachedChapterRow, 0, len(newChapters))
	for i, ch := range newChapters {
		idx := baseIdx + i
		cleanTitle := legado.ApplyReplaceRules(ch.Title, replaceRules, true, sourceScope)
		cleanText := legado.ApplyReplaceRules(ch.Content, replaceRules, false, sourceScope)
		xhtml, sumHex := packager.BuildChapterXHTML(cleanTitle, cleanText)
		allEPUBChapters = append(allEPUBChapters, packager.EPUBChapter{
			Index:      idx,
			Title:      cleanTitle,
			CleanXHTML: xhtml,
		})
		addedRows = append(addedRows, cachedChapterRow{
			idx:         idx,
			title:       cleanTitle,
			url:         ch.URL,
			cleanXHTML:  xhtml,
			contentHash: sumHex,
		})
	}

	identifier := StableIdentifier(workID)
	metaHash := ComputeMetaHash(title, author, identifier)
	var buf bytes.Buffer
	if err := packager.WriteReproducibleEPUB(&buf, packager.EPUBMeta{
		Identifier:  identifier,
		Title:       title,
		Author:      author,
		Description: desc,
		Language:    "zh-CN",
		Tags:        tags,
	}, allEPUBChapters); err != nil {
		return IngestResult{}, err
	}
	fileBytes := buf.Bytes()

	// Step 1: Write & fsync new EPUB file to FUSE/library BEFORE opening SQLite transaction.
	newHash, fullSHA, dstPath, preExisting, err := s.writeAndSyncLibraryFile(fileBytes, "epub")
	if err != nil {
		return IngestResult{}, err
	}

	now := time.Now().Unix()
	origName := sanitizeFileName(title) + ".epub"
	fnMD5Sum := md5.Sum([]byte(origName))
	fnMD5 := hex.EncodeToString(fnMD5Sum[:])

	// Step 2: Single SQLite transaction migrating library_books, book_versions, books, book_configs, book_notes.
	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		if !preExisting {
			_ = removeFileAndEmptyDir(dstPath)
		}
		return IngestResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			if !preExisting {
				_ = removeFileAndEmptyDir(dstPath)
			}
		}
	}()

	for _, ch := range addedRows {
		_, err = tx.ExecContext(ctx, `
INSERT INTO serial_chapters (work_id, chapter_idx, title, chapter_url, clean_xhtml, content_hash)
VALUES (?, ?, ?, ?, ?, ?)`,
			workID, ch.idx, ch.title, ch.url, ch.cleanXHTML, ch.contentHash)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: insert appended chapter %d: %w", ch.idx, err)
		}
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO library_books (
  hash, work_id, format, size, file_name, original_filename, filename_md5, full_sha256,
  created_at, updated_at
) VALUES (?, ?, 'EPUB', ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(hash) DO UPDATE SET size=excluded.size, full_sha256=excluded.full_sha256, updated_at=excluded.updated_at`,
		newHash, workID, int64(len(fileBytes)), newHash+".epub", origName, fnMD5, fullSHA, now, now)
	if err != nil {
		return IngestResult{}, fmt.Errorf("serial: insert new library_book: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO book_versions (id, work_id, old_hash, new_hash, chapter_count, created_at)
VALUES (?, ?, ?, ?, ?, ?)`,
		uuid.NewString(), workID, oldHash, newHash, len(allEPUBChapters), now)
	if err != nil {
		return IngestResult{}, fmt.Errorf("serial: insert book_versions: %w", err)
	}

	if _, err = tx.ExecContext(ctx, `UPDATE library_books SET superseded_at = ?, updated_at = ? WHERE hash = ? AND superseded_at IS NULL`, now, now, oldHash); err != nil {
		return IngestResult{}, fmt.Errorf("serial: tombstone old library_book: %w", err)
	}

	_, err = tx.ExecContext(ctx, `UPDATE works SET primary_hash = ?, updated_at = ? WHERE id = ?`, newHash, now, workID)
	if err != nil {
		return IngestResult{}, fmt.Errorf("serial: update work primary_hash: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
UPDATE serial_sources SET chapter_count = ?, last_checked_at = ?, last_updated_at = ? WHERE work_id = ?`,
		len(allEPUBChapters), now, now, workID)
	if err != nil {
		return IngestResult{}, fmt.Errorf("serial: update serial_sources: %w", err)
	}

	// Migrate books rows from old_hash -> new_hash for all live user bookshelves, tombstoning old_hash.
	_, err = tx.ExecContext(ctx, `
INSERT INTO books (
  user_id, book_hash, meta_hash, format, title, source_title, original_filename, author,
  group_id, group_name, group_updated_at, tags, progress, reading_status, reading_status_updated_at,
  cover_hash, cover_updated_at, page_count, metadata, metadata_updated_at,
  created_at, updated_at, deleted_at, uploaded_at, synced_at
)
SELECT
  user_id, ?, COALESCE(meta_hash, ?), 'EPUB', title, source_title, original_filename, author,
  group_id, group_name, group_updated_at, tags, progress, reading_status, reading_status_updated_at,
  cover_hash, cover_updated_at, page_count, metadata, metadata_updated_at,
  created_at, ?, NULL, uploaded_at, ?
FROM books WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash) DO UPDATE SET updated_at=excluded.updated_at, deleted_at=NULL, synced_at=excluded.synced_at`,
		newHash, metaHash, now, now, oldHash)
	if err != nil {
		return IngestResult{}, fmt.Errorf("serial: migrate books: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE books SET deleted_at = ?, updated_at = ?, synced_at = ? WHERE book_hash = ? AND deleted_at IS NULL`, now, now, now, oldHash); err != nil {
		return IngestResult{}, fmt.Errorf("serial: tombstone old books: %w", err)
	}

	// Migrate book_configs (reading progress / location / xpointer / view_settings) -> new_hash.
	_, err = tx.ExecContext(ctx, `
INSERT INTO book_configs (
  user_id, book_hash, meta_hash, location, xpointer, progress, rsvp_position,
  search_config, view_settings, tts_packs, created_at, updated_at, deleted_at
)
SELECT
  user_id, ?, COALESCE(meta_hash, ?), location, xpointer, progress, rsvp_position,
  search_config, view_settings, tts_packs, created_at, ?, NULL
FROM book_configs WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash) DO UPDATE SET
  location=excluded.location, xpointer=excluded.xpointer, progress=excluded.progress,
  updated_at=excluded.updated_at, deleted_at=NULL`,
		newHash, metaHash, now, oldHash)
	if err != nil {
		return IngestResult{}, fmt.Errorf("serial: migrate book_configs: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE book_configs SET deleted_at = ?, updated_at = ? WHERE book_hash = ? AND deleted_at IS NULL`, now, now, oldHash); err != nil {
		return IngestResult{}, fmt.Errorf("serial: tombstone old book_configs: %w", err)
	}

	// Migrate book_notes (highlights / annotations with stable EPUB CFI) -> new_hash.
	_, err = tx.ExecContext(ctx, `
INSERT INTO book_notes (
  user_id, book_hash, id, meta_hash, type, cfi, xpointer0, xpointer1, page,
  text, style, color, note, global, ink, crosspoint, created_at, updated_at, deleted_at
)
SELECT
  user_id, ?, id, COALESCE(meta_hash, ?), type, cfi, xpointer0, xpointer1, page,
  text, style, color, note, global, ink, crosspoint, created_at, ?, NULL
FROM book_notes WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash, id) DO UPDATE SET
  cfi=excluded.cfi, text=excluded.text, note=excluded.note, updated_at=excluded.updated_at, deleted_at=NULL`,
		newHash, metaHash, now, oldHash)
	if err != nil {
		return IngestResult{}, fmt.Errorf("serial: migrate book_notes: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE book_notes SET deleted_at = ?, updated_at = ? WHERE book_hash = ? AND deleted_at IS NULL`, now, now, oldHash); err != nil {
		return IngestResult{}, fmt.Errorf("serial: tombstone old book_notes: %w", err)
	}

	if s.TestHookFailBeforeCommit != nil {
		if herr := s.TestHookFailBeforeCommit(); herr != nil {
			return IngestResult{}, herr
		}
	}
	if err := tx.Commit(); err != nil {
		return IngestResult{}, err
	}
	committed = true

	return IngestResult{
		WorkID:       workID,
		Hash:         newHash,
		OldHash:      oldHash,
		MetaHash:     metaHash,
		Format:       "EPUB",
		ChapterCount: len(allEPUBChapters),
		AddedCount:   len(addedRows),
		IsSerial:     true,
		FilePath:     dstPath,
	}, nil
}

// RebuildAllChapters performs an explicit full re-fetch/re-purify rebuild of an EPUB3 serial
// (replacing all cached serial_chapters with freshly purified XHTML under current ReplaceRules).
// Callers should warn users that existing EPUB CFI highlights may shift when old chapters change.
func (s *Service) RebuildAllChapters(ctx context.Context, workID string, allChapters []ChapterInput, replaceRules []legado.ReplaceRule, sourceScope string) (IngestResult, error) {
	if len(allChapters) == 0 {
		return IngestResult{}, errors.New("serial: at least one chapter is required for rebuild")
	}
	var oldHash, title, authorsJSON, desc, tagsJSON string
	if err := s.st.R.QueryRowContext(ctx, `
SELECT w.primary_hash, w.title, w.authors, w.description, w.tags
FROM works w
JOIN serial_sources ss ON ss.work_id = w.id
WHERE w.id = ?`, workID).Scan(&oldHash, &title, &authorsJSON, &desc, &tagsJSON); err != nil {
		return IngestResult{}, fmt.Errorf("serial: load serial work %s: %w", workID, err)
	}
	var authors, tags []string
	_ = json.Unmarshal([]byte(authorsJSON), &authors)
	_ = json.Unmarshal([]byte(tagsJSON), &tags)
	author := strings.Join(authors, ", ")

	allEPUB := make([]packager.EPUBChapter, 0, len(allChapters))
	rows := make([]cachedChapterRow, 0, len(allChapters))
	for i, ch := range allChapters {
		cleanTitle := legado.ApplyReplaceRules(ch.Title, replaceRules, true, sourceScope)
		cleanText := legado.ApplyReplaceRules(ch.Content, replaceRules, false, sourceScope)
		xhtml, sumHex := packager.BuildChapterXHTML(cleanTitle, cleanText)
		allEPUB = append(allEPUB, packager.EPUBChapter{Index: i, Title: cleanTitle, CleanXHTML: xhtml})
		rows = append(rows, cachedChapterRow{idx: i, title: cleanTitle, url: ch.URL, cleanXHTML: xhtml, contentHash: sumHex})
	}

	identifier := StableIdentifier(workID)
	metaHash := ComputeMetaHash(title, author, identifier)
	var buf bytes.Buffer
	if err := packager.WriteReproducibleEPUB(&buf, packager.EPUBMeta{
		Identifier:  identifier,
		Title:       title,
		Author:      author,
		Description: desc,
		Language:    "zh-CN",
		Tags:        tags,
	}, allEPUB); err != nil {
		return IngestResult{}, err
	}
	fileBytes := buf.Bytes()

	newHash, fullSHA, dstPath, preExisting, err := s.writeAndSyncLibraryFile(fileBytes, "epub")
	if err != nil {
		return IngestResult{}, err
	}
	now := time.Now().Unix()
	origName := sanitizeFileName(title) + ".epub"
	fnMD5Sum := md5.Sum([]byte(origName))
	fnMD5 := hex.EncodeToString(fnMD5Sum[:])

	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		if !preExisting {
			_ = removeFileAndEmptyDir(dstPath)
		}
		return IngestResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			if !preExisting {
				_ = removeFileAndEmptyDir(dstPath)
			}
		}
	}()

	if _, err = tx.ExecContext(ctx, `DELETE FROM serial_chapters WHERE work_id = ?`, workID); err != nil {
		return IngestResult{}, err
	}
	for _, ch := range rows {
		if _, err = tx.ExecContext(ctx, `
INSERT INTO serial_chapters (work_id, chapter_idx, title, chapter_url, clean_xhtml, content_hash)
VALUES (?, ?, ?, ?, ?, ?)`, workID, ch.idx, ch.title, ch.url, ch.cleanXHTML, ch.contentHash); err != nil {
			return IngestResult{}, err
		}
	}
	if _, err = tx.ExecContext(ctx, `
INSERT INTO library_books (
  hash, work_id, format, size, file_name, original_filename, filename_md5, full_sha256, created_at, updated_at
) VALUES (?, ?, 'EPUB', ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(hash) DO UPDATE SET size=excluded.size, full_sha256=excluded.full_sha256, updated_at=excluded.updated_at`,
		newHash, workID, int64(len(fileBytes)), newHash+".epub", origName, fnMD5, fullSHA, now, now); err != nil {
		return IngestResult{}, err
	}
	if newHash != oldHash {
		if _, err = tx.ExecContext(ctx, `
INSERT INTO book_versions (id, work_id, old_hash, new_hash, chapter_count, created_at)
VALUES (?, ?, ?, ?, ?, ?)`, uuid.NewString(), workID, oldHash, newHash, len(allEPUB), now); err != nil {
			return IngestResult{}, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE library_books SET superseded_at = ?, updated_at = ? WHERE hash = ? AND superseded_at IS NULL`, now, now, oldHash); err != nil {
			return IngestResult{}, fmt.Errorf("serial: tombstone old library_book: %w", err)
		}
		if _, err = tx.ExecContext(ctx, `UPDATE works SET primary_hash = ?, updated_at = ? WHERE id = ?`, newHash, now, workID); err != nil {
			return IngestResult{}, err
		}
		if _, err = tx.ExecContext(ctx, `
INSERT INTO books (
  user_id, book_hash, meta_hash, format, title, source_title, original_filename, author,
  group_id, group_name, group_updated_at, tags, progress, reading_status, reading_status_updated_at,
  cover_hash, cover_updated_at, page_count, metadata, metadata_updated_at,
  created_at, updated_at, deleted_at, uploaded_at, synced_at
)
SELECT
  user_id, ?, COALESCE(meta_hash, ?), 'EPUB', title, source_title, original_filename, author,
  group_id, group_name, group_updated_at, tags, progress, reading_status, reading_status_updated_at,
  cover_hash, cover_updated_at, page_count, metadata, metadata_updated_at,
  created_at, ?, NULL, uploaded_at, ?
FROM books WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash) DO UPDATE SET updated_at=excluded.updated_at, deleted_at=NULL, synced_at=excluded.synced_at`,
			newHash, metaHash, now, now, oldHash); err != nil {
			return IngestResult{}, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE books SET deleted_at = ?, updated_at = ?, synced_at = ? WHERE book_hash = ? AND deleted_at IS NULL`, now, now, now, oldHash); err != nil {
			return IngestResult{}, err
		}
		if _, err = tx.ExecContext(ctx, `
INSERT INTO book_configs (
  user_id, book_hash, meta_hash, location, xpointer, progress, rsvp_position,
  search_config, view_settings, tts_packs, created_at, updated_at, deleted_at
)
SELECT
  user_id, ?, COALESCE(meta_hash, ?), location, xpointer, progress, rsvp_position,
  search_config, view_settings, tts_packs, created_at, ?, NULL
FROM book_configs WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash) DO UPDATE SET location=excluded.location, xpointer=excluded.xpointer, progress=excluded.progress, updated_at=excluded.updated_at, deleted_at=NULL`,
			newHash, metaHash, now, oldHash); err != nil {
			return IngestResult{}, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE book_configs SET deleted_at = ?, updated_at = ? WHERE book_hash = ? AND deleted_at IS NULL`, now, now, oldHash); err != nil {
			return IngestResult{}, err
		}
		// Migrate book_notes (highlights / annotations) -> new_hash and tombstone old_hash rows.
		if _, err = tx.ExecContext(ctx, `
INSERT INTO book_notes (
  user_id, book_hash, id, meta_hash, type, cfi, xpointer0, xpointer1, page,
  text, style, color, note, global, ink, crosspoint, created_at, updated_at, deleted_at
)
SELECT
  user_id, ?, id, COALESCE(meta_hash, ?), type, cfi, xpointer0, xpointer1, page,
  text, style, color, note, global, ink, crosspoint, created_at, ?, NULL
FROM book_notes WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash, id) DO UPDATE SET
  cfi=excluded.cfi, text=excluded.text, note=excluded.note, updated_at=excluded.updated_at, deleted_at=NULL`,
			newHash, metaHash, now, oldHash); err != nil {
			return IngestResult{}, fmt.Errorf("serial: migrate book_notes on rebuild: %w", err)
		}
		if _, err = tx.ExecContext(ctx, `UPDATE book_notes SET deleted_at = ?, updated_at = ? WHERE book_hash = ? AND deleted_at IS NULL`, now, now, oldHash); err != nil {
			return IngestResult{}, fmt.Errorf("serial: tombstone old book_notes on rebuild: %w", err)
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE serial_sources SET chapter_count = ?, last_checked_at = ?, last_updated_at = ? WHERE work_id = ?`, len(allEPUB), now, now, workID); err != nil {
		return IngestResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return IngestResult{}, err
	}
	committed = true
	return IngestResult{
		WorkID: workID, Hash: newHash, OldHash: oldHash, MetaHash: metaHash,
		Format: "EPUB", ChapterCount: len(allEPUB), AddedCount: len(allEPUB), IsSerial: true, FilePath: dstPath,
	}, nil
}

// IsSerialWork reports whether workID has an active EPUB3 serial_sources binding.
func (s *Service) IsSerialWork(ctx context.Context, workID string) bool {
	var one int
	return s.st.R.QueryRowContext(ctx, `SELECT 1 FROM serial_sources WHERE work_id = ?`, workID).Scan(&one) == nil
}

type cachedChapterRow struct {
	idx         int
	title       string
	url         string
	cleanXHTML  []byte
	contentHash string
}

func (s *Service) writeAndSyncLibraryFile(data []byte, ext string) (bookHash, fullSHA, dstPath string, preExisting bool, err error) {
	bookHash, err = hash.PartialMD5(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", "", "", false, err
	}
	sum256 := sha256.Sum256(data)
	fullSHA = hex.EncodeToString(sum256[:])
	dstPath = s.libraryFilePath(bookHash, ext)
	// Content-addressed file already on disk: keep it verbatim (never overwrite or delete it).
	// Its bytes may differ from this pack even under the same partialMD5 (sampled hash), so the
	// recorded full_sha256 must describe what is actually served.
	if f, statErr := os.Open(dstPath); statErr == nil {
		h := sha256.New()
		_, copyErr := io.Copy(h, f)
		closeErr := f.Close()
		if copyErr != nil {
			return "", "", "", false, copyErr
		}
		if closeErr != nil {
			return "", "", "", false, closeErr
		}
		return bookHash, hex.EncodeToString(h.Sum(nil)), dstPath, true, nil
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		return "", "", "", false, err
	}
	tmpPath := dstPath + ".tmp-" + uuid.NewString()[:8]
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return "", "", "", false, err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return "", "", "", false, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return "", "", "", false, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", "", false, err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", "", false, err
	}
	return bookHash, fullSHA, dstPath, preExisting, nil
}

func removeFileAndEmptyDir(path string) error {
	if path == "" {
		return nil
	}
	err := os.Remove(path)
	_ = os.Remove(filepath.Dir(path))
	return err
}

func nonEmptySlice(s string) []string {
	if t := strings.TrimSpace(s); t != "" {
		return []string{t}
	}
	return []string{}
}

func nullableStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func sanitizeFileName(name string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "*", "_", "?", "_", `"`, "_", "<", "_", ">", "_", "|", "_")
	out := strings.TrimSpace(r.Replace(name))
	if out == "" {
		return "book"
	}
	return out
}
