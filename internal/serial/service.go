// Package serial manages reproducible EPUB3 serial ingestion, immutable per-chapter
// XHTML caching (serial_chapters), crash-safe FUSE-first writes, and transactional
// user progress/annotation migration across versions (book_versions).
//
// Format rule: incremental in-place serial updates are strictly EPUB3-only.
// Static TXT exports are one-shot snapshots and never create serial_sources rows.
package serial

import (
	"bufio"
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
	"sync"
	"time"

	"github.com/google/uuid"

	"bookroom/internal/apperr"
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

// Serial ingestion budgets (F-20/B-12). Exported so callers that fetch a TOC
// (handlers_discover) can enforce the same ceilings before fetching chapter
// bodies; the service re-checks them as the last line of defence. Pure safety
// ceilings stay constants, not Config knobs (foundation contract §1).
const (
	// MaxChapters caps chapters per serial book (audit suggestion: 20000).
	MaxChapters = 20000
	// MaxChapterBytes caps one chapter's raw fetched content.
	MaxChapterBytes = 8 << 20
	// MaxTotalChapterBytes caps cumulative raw chapter content per book.
	MaxTotalChapterBytes int64 = 256 << 20
	// MaxSerialFileBytes caps the packaged EPUB/TXT written to disk.
	MaxSerialFileBytes   int64 = 512 << 20
	maxChapterTitleBytes       = 16 << 10
	maxChapterURLBytes         = 8 << 10
)

// validateChapterInputs enforces count/per-chapter/total budgets against
// existingCount/existingBytes already stored for the work (append path).
func validateChapterInputs(ctx context.Context, chapters []ChapterInput, existingCount int, existingBytes int64) error {
	if existingCount < 0 || existingCount+len(chapters) > MaxChapters {
		return apperr.TooLarge("serial: chapter count exceeds limit")
	}
	total := existingBytes
	for i, ch := range chapters {
		if i%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if len(ch.Content) > MaxChapterBytes {
			return apperr.TooLarge("serial: chapter content exceeds limit")
		}
		if len(ch.Title) > maxChapterTitleBytes || len(ch.URL) > maxChapterURLBytes {
			return apperr.TooLarge("serial: chapter title or URL exceeds limit")
		}
		total += int64(len(ch.Content))
		if total > MaxTotalChapterBytes {
			return apperr.TooLarge("serial: total chapter content exceeds limit")
		}
	}
	return nil
}

// insertCachedChapters inserts rows with one prepared statement inside tx
// instead of re-parsing the INSERT per chapter (F-20).
func insertCachedChapters(ctx context.Context, tx *sql.Tx, workID string, rows []cachedChapterRow) error {
	if len(rows) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO serial_chapters (work_id, chapter_idx, title, chapter_url, clean_xhtml, content_hash)
VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, ch := range rows {
		if _, err := stmt.ExecContext(ctx, workID, ch.idx, ch.title, ch.url, ch.cleanXHTML, ch.contentHash); err != nil {
			return fmt.Errorf("serial: insert serial_chapter %d: %w", ch.idx, err)
		}
	}
	return nil
}

// keyedMutex serializes in-process mutations per workID while releasing idle entries.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedMutexEntry
}

type keyedMutexEntry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*keyedMutexEntry)
	}
	entry := k.locks[key]
	if entry == nil {
		entry = &keyedMutexEntry{}
		k.locks[key] = entry
	}
	entry.refs++
	k.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		k.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}

// Service orchestrates crash-safe EPUB3 serial ingest, incremental updates, and static TXT snapshots.
type Service struct {
	st       *store.Store
	libDir   string
	coverDir string

	// TestHookFailBeforeCommit lets tests inject a simulated SQLite TX failure AFTER the
	// new EPUB3 has been fsync'd to FUSE/disk, verifying orphan-file cleanup.
	TestHookFailBeforeCommit func() error

	workLocks keyedMutex
}

// New creates a serial Service writing physical books under filepath.Join(dataDir, "library").
func New(st *store.Store, dataDir string) *Service {
	return &Service{
		st:       st,
		libDir:   filepath.Join(dataDir, "library"),
		coverDir: filepath.Join(dataDir, "covers"),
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

func (s *Service) coverPath(coverFile string) string {
	if len(coverFile) < 2 {
		return filepath.Join(s.coverDir, coverFile)
	}
	return filepath.Join(s.coverDir, coverFile[:2], coverFile)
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

	if err := validateChapterInputs(ctx, in.Chapters, 0, 0); err != nil {
		return IngestResult{}, err
	}
	if len(in.CoverBytes) > packager.MaxCoverBytes {
		return IngestResult{}, apperr.TooLarge("serial: cover exceeds limit")
	}

	workSeed := uuid.NewString()
	workIDSum := md5.Sum([]byte(workSeed))
	workID := "wk_" + hex.EncodeToString(workIDSum[:])
	identifier := StableIdentifier(workID)
	metaHash := ComputeMetaHash(in.Title, in.Author, identifier)

	var (
		ext         string
		cachedChs   []cachedChapterRow
		isSerial    bool
		bookHash    string
		fullSHA     string
		dstPath     string
		fileSize    int64
		createdFile bool
		err         error
	)

	// Stream the packaged book to a temp file (hashing as we go) instead of
	// holding input + XHTML slice + EPUB buffer + fileBytes copies (F-20).
	if format == "TXT" {
		ext = "txt"
		isSerial = false
		i := 0
		bookHash, fullSHA, dstPath, fileSize, createdFile, err = s.buildAndPublishLibraryFile(ctx, "", ext, func(w io.Writer) error {
			return packager.WriteStaticTXTStream(ctx, w, packager.EPUBMeta{
				Title: in.Title, Author: in.Author, Description: in.Description,
			}, func() (packager.TXTChapter, bool, error) {
				if i >= len(in.Chapters) {
					return packager.TXTChapter{}, false, nil
				}
				ch := in.Chapters[i]
				i++
				return packager.TXTChapter{
					Title:   legado.ApplyReplaceRulesContext(ctx, ch.Title, in.ReplaceRules, true, in.SourceScope),
					Content: legado.ApplyReplaceRulesContext(ctx, ch.Content, in.ReplaceRules, false, in.SourceScope),
				}, true, nil
			})
		})
	} else {
		ext = "epub"
		isSerial = true
		cachedChs = make([]cachedChapterRow, 0, len(in.Chapters))
		i := 0
		bookHash, fullSHA, dstPath, fileSize, createdFile, err = s.buildAndPublishLibraryFile(ctx, "", ext, func(w io.Writer) error {
			return packager.WriteReproducibleEPUBStream(ctx, w, packager.EPUBMeta{
				Identifier: identifier, Title: in.Title, Author: in.Author,
				Description: in.Description, Language: "zh-CN", Tags: in.Tags,
				CoverBytes: in.CoverBytes, CoverMIME: in.CoverMIME,
			}, func() (packager.EPUBChapter, bool, error) {
				if i >= len(in.Chapters) {
					return packager.EPUBChapter{}, false, nil
				}
				ch := in.Chapters[i]
				idx := i
				i++
				cleanTitle := legado.ApplyReplaceRulesContext(ctx, ch.Title, in.ReplaceRules, true, in.SourceScope)
				cleanText := legado.ApplyReplaceRulesContext(ctx, ch.Content, in.ReplaceRules, false, in.SourceScope)
				xhtml, sumHex := packager.BuildChapterXHTML(cleanTitle, cleanText)
				cachedChs = append(cachedChs, cachedChapterRow{
					idx: idx, title: cleanTitle, url: ch.URL, cleanXHTML: xhtml, contentHash: sumHex,
				})
				return packager.EPUBChapter{Index: idx, Title: cleanTitle, CleanXHTML: xhtml}, true, nil
			})
		})
	}
	if err != nil {
		return IngestResult{}, err
	}
	cleanupNewFiles := func() {
		if createdFile {
			_ = removeFileAndEmptyDir(dstPath)
		}
	}

	coverFile, coverHash, createdCover, err := s.prepareCoverFile(workID, in.CoverBytes, in.CoverMIME)
	if err != nil {
		cleanupNewFiles()
		return IngestResult{}, err
	}
	if createdCover {
		prevCleanup := cleanupNewFiles
		coverPath := s.coverPath(coverFile)
		cleanupNewFiles = func() {
			prevCleanup()
			_ = removeFileAndEmptyDir(coverPath)
		}
	}

	now := time.Now().UnixMilli()
	authorsJSON, _ := json.Marshal(nonEmptySlice(in.Author))
	tagsJSON, _ := json.Marshal(in.Tags)
	origName := sanitizeFileName(in.Title) + "." + ext
	fnMD5Sum := md5.Sum([]byte(origName))
	fnMD5 := hex.EncodeToString(fnMD5Sum[:])

	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		cleanupNewFiles()
		return IngestResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			cleanupNewFiles()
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
		if createdCover {
			_ = removeFileAndEmptyDir(s.coverPath(coverFile))
		}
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
		if err := verifyExistingLibraryHashTx(ctx, tx, workID, bookHash, fileSize, fullSHA, dstPath); err != nil {
			return IngestResult{}, err
		}

		_, err = tx.ExecContext(ctx, `
INSERT INTO works (
  id, primary_hash, title, authors, norm_title, norm_author, description, language, tags,
  work_type, metadata_source, cover_file, cover_hash, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, 'zh-CN', ?, 'webnovel', ?, ?, ?, ?, ?)`,
			workID, bookHash, in.Title, string(authorsJSON), searchrank.Fold(in.Title), searchrank.Fold(in.Author),
			in.Description, string(tagsJSON), in.SourceID, coverFile, coverHash, now, now)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: insert work: %w", err)
		}

		_, err = tx.ExecContext(ctx, `
INSERT INTO library_books (
  hash, work_id, format, size, file_name, original_filename, filename_md5, full_sha256,
  added_by, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			bookHash, workID, format, fileSize, bookHash+"."+ext, origName, fnMD5, fullSHA,
			nullableStr(in.UserID), now, now)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: insert library_book: %w", err)
		}
	}

	if in.UserID != "" {
		shelf := store.NormalizeShelf(in.Shelf)
		var groupID, groupName any
		var groupUpdatedAt any
		if shelf != "" {
			gsum := md5.Sum([]byte(shelf))
			groupID = hex.EncodeToString(gsum[:])[:7]
			groupName = shelf
			groupUpdatedAt = now
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO books (
  user_id, book_hash, meta_hash, format, title, original_filename, author,
  group_id, group_name, group_updated_at, created_at, updated_at, synced_at, deleted_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
ON CONFLICT(user_id, book_hash) DO UPDATE SET
  meta_hash = excluded.meta_hash,
  format = excluded.format,
  title = excluded.title,
  original_filename = excluded.original_filename,
  author = excluded.author,
  group_id = COALESCE(excluded.group_id, books.group_id),
  group_name = COALESCE(excluded.group_name, books.group_name),
  group_updated_at = COALESCE(excluded.group_updated_at, books.group_updated_at),
  updated_at = excluded.updated_at,
  synced_at = excluded.synced_at,
  deleted_at = NULL`,
			in.UserID, bookHash, metaHash, format, in.Title, origName, in.Author,
			groupID, groupName, groupUpdatedAt, now, now, now)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: upsert user book: %w", err)
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO user_work_states (
  user_id, work_id, group_name, group_updated_at, reading_status, reading_status_updated_at,
  progress, progress_book_hash, last_read_at, updated_at
) VALUES (?, ?, ?, ?, '', 0, NULL, NULL, NULL, ?)
ON CONFLICT (user_id, work_id) DO UPDATE SET
  group_name = excluded.group_name,
  group_updated_at = excluded.group_updated_at,
  updated_at = excluded.updated_at`,
			in.UserID, workID, shelf, groupUpdatedAtValue(shelf, now), now)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: upsert user work state: %w", err)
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
		if err := insertCachedChapters(ctx, tx, workID, cachedChs); err != nil {
			return IngestResult{}, err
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
//  1. Reuses verbatim cached clean_xhtml bytes from serial_chapters for existing chapters
//     (unaffected by later ReplaceRule changes so existing EPUB CFI annotations never drift).
//  2. Applies replaceRules ONLY to newly appended chapters.
//  3. Writes & fsyncs the new EPUB3 to FUSE/library BEFORE starting the SQLite transaction.
//  4. Atomically migrates books, book_configs, book_notes, work states, KO sync links and stats
//     from old_hash -> new_hash, tombstones old_hash rows, records book_versions, and updates works.primary_hash.
//  5. On TX failure, immediately deletes only a newly created orphan EPUB file.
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
	unlock := s.workLocks.lock(workID)
	defer unlock()

	// Load existing work metadata & immutable cached chapters from local SQLite.
	var title, authorsJSON, desc, tagsJSON, coverFile string
	err := s.st.R.QueryRowContext(ctx, `
SELECT w.title, w.authors, w.description, w.tags, COALESCE(w.cover_file, '')
FROM works w
JOIN serial_sources s ON s.work_id = w.id
WHERE w.id = ?`, workID).Scan(&title, &authorsJSON, &desc, &tagsJSON, &coverFile)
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
	coverBytes, coverMIME := s.loadWorkCover(coverFile)

	// Aggregate first so budgets are enforced before streaming anything.
	var existingCount, existingMaxIdx int
	var existingBytes int64
	if err := s.st.R.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(MAX(chapter_idx), -1), COALESCE(SUM(LENGTH(clean_xhtml)), 0)
FROM serial_chapters WHERE work_id = ?`, workID).Scan(&existingCount, &existingMaxIdx, &existingBytes); err != nil {
		return IngestResult{}, err
	}
	if existingCount > 0 && existingMaxIdx != existingCount-1 {
		return IngestResult{}, apperr.Conflict("serial: cached chapters are not contiguous")
	}
	if err := validateChapterInputs(ctx, newChapters, existingCount, existingBytes); err != nil {
		return IngestResult{}, err
	}
	baseIdx := existingCount
	totalChapters := existingCount + len(newChapters)
	addedRows := make([]cachedChapterRow, 0, len(newChapters))

	identifier := StableIdentifier(workID)
	metaHash := ComputeMetaHash(title, author, identifier)

	// Stream existing chapters from a DB cursor (one XHTML in memory at a
	// time, reused verbatim for CFI stability) then the new chapters,
	// straight into the temp EPUB file (F-20). The whole book is never
	// materialised as slices/buffers in this process.
	rows, err := s.st.R.QueryContext(ctx, `
SELECT chapter_idx, title, clean_xhtml
FROM serial_chapters WHERE work_id = ? ORDER BY chapter_idx ASC`, workID)
	if err != nil {
		return IngestResult{}, err
	}
	defer rows.Close()
	newIdx := 0
	newHash, fullSHA, dstPath, fileSize, createdFile, err := s.buildAndPublishLibraryFile(ctx, workID, "epub", func(w io.Writer) error {
		return packager.WriteReproducibleEPUBStream(ctx, w, packager.EPUBMeta{
			Identifier: identifier, Title: title, Author: author,
			Description: desc, Language: "zh-CN", Tags: tags,
			CoverBytes: coverBytes, CoverMIME: coverMIME,
		}, func() (packager.EPUBChapter, bool, error) {
			if rows.Next() {
				var idx int
				var chTitle string
				var xhtml []byte
				if err := rows.Scan(&idx, &chTitle, &xhtml); err != nil {
					return packager.EPUBChapter{}, false, err
				}
				return packager.EPUBChapter{Index: idx, Title: chTitle, CleanXHTML: xhtml}, true, nil
			}
			// Release the read connection before publish queries the DB.
			rows.Close()
			if err := rows.Err(); err != nil {
				return packager.EPUBChapter{}, false, err
			}
			if newIdx >= len(newChapters) {
				return packager.EPUBChapter{}, false, nil
			}
			ch := newChapters[newIdx]
			idx := baseIdx + newIdx
			newIdx++
			cleanTitle := legado.ApplyReplaceRulesContext(ctx, ch.Title, replaceRules, true, sourceScope)
			cleanText := legado.ApplyReplaceRulesContext(ctx, ch.Content, replaceRules, false, sourceScope)
			xhtml, sumHex := packager.BuildChapterXHTML(cleanTitle, cleanText)
			addedRows = append(addedRows, cachedChapterRow{
				idx: idx, title: cleanTitle, url: ch.URL, cleanXHTML: xhtml, contentHash: sumHex,
			})
			return packager.EPUBChapter{Index: idx, Title: cleanTitle, CleanXHTML: xhtml}, true, nil
		})
	})
	rows.Close()
	if err != nil {
		return IngestResult{}, err
	}

	now := time.Now().UnixMilli()
	origName := sanitizeFileName(title) + ".epub"
	fnMD5Sum := md5.Sum([]byte(origName))
	fnMD5 := hex.EncodeToString(fnMD5Sum[:])

	// Step 2: Single SQLite transaction migrating active version and all user-facing references.
	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		if createdFile {
			_ = removeFileAndEmptyDir(dstPath)
		}
		return IngestResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			if createdFile {
				_ = removeFileAndEmptyDir(dstPath)
			}
		}
	}()

	// Read the version baseline inside BEGIN IMMEDIATE so the migration cannot act on a stale old_hash.
	var oldHash string
	var chapterCount int
	err = tx.QueryRowContext(ctx, `
SELECT w.primary_hash, s.chapter_count
FROM works w
JOIN serial_sources s ON s.work_id = w.id
WHERE w.id = ?`, workID).Scan(&oldHash, &chapterCount)
	if errors.Is(err, sql.ErrNoRows) {
		return IngestResult{}, errors.New("serial: work is not an EPUB3 serial")
	}
	if err != nil {
		return IngestResult{}, err
	}
	if chapterCount != baseIdx {
		return IngestResult{}, apperr.Conflict("serial: concurrent chapter update detected")
	}

	if err := verifyExistingLibraryHashTx(ctx, tx, workID, newHash, fileSize, fullSHA, dstPath); err != nil {
		return IngestResult{}, err
	}

	if err := insertCachedChapters(ctx, tx, workID, addedRows); err != nil {
		return IngestResult{}, err
	}

	if err := upsertSerialLibraryBookTx(ctx, tx, workID, newHash, origName, fnMD5, fileSize, fullSHA, dstPath, now); err != nil {
		return IngestResult{}, err
	}

	if newHash != oldHash {
		if err := migrateSerialVersionTx(ctx, tx, workID, oldHash, newHash, metaHash, totalChapters, now); err != nil {
			return IngestResult{}, err
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE works SET primary_hash = ?, updated_at = ? WHERE id = ?`, newHash, now, workID); err != nil {
		return IngestResult{}, fmt.Errorf("serial: update work primary_hash: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
UPDATE serial_sources SET chapter_count = ?, last_checked_at = ?, last_updated_at = ? WHERE work_id = ?`,
		totalChapters, now, now, workID)
	if err != nil {
		return IngestResult{}, fmt.Errorf("serial: update serial_sources: %w", err)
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
		ChapterCount: totalChapters,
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
	unlock := s.workLocks.lock(workID)
	defer unlock()

	var title, authorsJSON, desc, tagsJSON, coverFile string
	if err := s.st.R.QueryRowContext(ctx, `
SELECT w.title, w.authors, w.description, w.tags, COALESCE(w.cover_file, '')
FROM works w
JOIN serial_sources ss ON ss.work_id = w.id
WHERE w.id = ?`, workID).Scan(&title, &authorsJSON, &desc, &tagsJSON, &coverFile); err != nil {
		return IngestResult{}, fmt.Errorf("serial: load serial work %s: %w", workID, err)
	}
	var authors, tags []string
	_ = json.Unmarshal([]byte(authorsJSON), &authors)
	_ = json.Unmarshal([]byte(tagsJSON), &tags)
	author := strings.Join(authors, ", ")
	coverBytes, coverMIME := s.loadWorkCover(coverFile)

	if err := validateChapterInputs(ctx, allChapters, 0, 0); err != nil {
		return IngestResult{}, err
	}
	rows := make([]cachedChapterRow, 0, len(allChapters))
	identifier := StableIdentifier(workID)
	metaHash := ComputeMetaHash(title, author, identifier)
	i := 0
	newHash, fullSHA, dstPath, fileSize, createdFile, err := s.buildAndPublishLibraryFile(ctx, workID, "epub", func(w io.Writer) error {
		return packager.WriteReproducibleEPUBStream(ctx, w, packager.EPUBMeta{
			Identifier: identifier, Title: title, Author: author,
			Description: desc, Language: "zh-CN", Tags: tags,
			CoverBytes: coverBytes, CoverMIME: coverMIME,
		}, func() (packager.EPUBChapter, bool, error) {
			if i >= len(allChapters) {
				return packager.EPUBChapter{}, false, nil
			}
			ch := allChapters[i]
			idx := i
			i++
			cleanTitle := legado.ApplyReplaceRulesContext(ctx, ch.Title, replaceRules, true, sourceScope)
			cleanText := legado.ApplyReplaceRulesContext(ctx, ch.Content, replaceRules, false, sourceScope)
			xhtml, sumHex := packager.BuildChapterXHTML(cleanTitle, cleanText)
			rows = append(rows, cachedChapterRow{idx: idx, title: cleanTitle, url: ch.URL, cleanXHTML: xhtml, contentHash: sumHex})
			return packager.EPUBChapter{Index: idx, Title: cleanTitle, CleanXHTML: xhtml}, true, nil
		})
	})
	if err != nil {
		return IngestResult{}, err
	}
	now := time.Now().UnixMilli()
	origName := sanitizeFileName(title) + ".epub"
	fnMD5Sum := md5.Sum([]byte(origName))
	fnMD5 := hex.EncodeToString(fnMD5Sum[:])

	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		if createdFile {
			_ = removeFileAndEmptyDir(dstPath)
		}
		return IngestResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			if createdFile {
				_ = removeFileAndEmptyDir(dstPath)
			}
		}
	}()

	var oldHash string
	err = tx.QueryRowContext(ctx, `
SELECT w.primary_hash
FROM works w
JOIN serial_sources ss ON ss.work_id = w.id
WHERE w.id = ?`, workID).Scan(&oldHash)
	if errors.Is(err, sql.ErrNoRows) {
		return IngestResult{}, fmt.Errorf("serial: load serial work %s: work is not an EPUB3 serial", workID)
	}
	if err != nil {
		return IngestResult{}, fmt.Errorf("serial: load serial work %s: %w", workID, err)
	}

	if err := verifyExistingLibraryHashTx(ctx, tx, workID, newHash, fileSize, fullSHA, dstPath); err != nil {
		return IngestResult{}, err
	}

	if _, err = tx.ExecContext(ctx, `DELETE FROM serial_chapters WHERE work_id = ?`, workID); err != nil {
		return IngestResult{}, err
	}
	if err := insertCachedChapters(ctx, tx, workID, rows); err != nil {
		return IngestResult{}, err
	}

	if err := upsertSerialLibraryBookTx(ctx, tx, workID, newHash, origName, fnMD5, fileSize, fullSHA, dstPath, now); err != nil {
		return IngestResult{}, err
	}
	if newHash != oldHash {
		if err := migrateSerialVersionTx(ctx, tx, workID, oldHash, newHash, metaHash, len(rows), now); err != nil {
			return IngestResult{}, err
		}
	} else if _, err = tx.ExecContext(ctx, `UPDATE works SET primary_hash = ?, updated_at = ? WHERE id = ?`, newHash, now, workID); err != nil {
		return IngestResult{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE serial_sources SET chapter_count = ?, last_checked_at = ?, last_updated_at = ? WHERE work_id = ?`, len(rows), now, now, workID); err != nil {
		return IngestResult{}, err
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
		WorkID: workID, Hash: newHash, OldHash: oldHash, MetaHash: metaHash,
		Format: "EPUB", ChapterCount: len(rows), AddedCount: len(rows), IsSerial: true, FilePath: dstPath,
	}, nil
}

// IsSerialWorkErr reports whether workID has an active EPUB3 serial_sources binding.
func (s *Service) IsSerialWorkErr(ctx context.Context, workID string) (bool, error) {
	var one int
	err := s.st.R.QueryRowContext(ctx, `SELECT 1 FROM serial_sources WHERE work_id = ?`, workID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// IsSerialWork reports whether workID has an active EPUB3 serial_sources binding.
func (s *Service) IsSerialWork(ctx context.Context, workID string) bool {
	ok, err := s.IsSerialWorkErr(ctx, workID)
	return err == nil && ok
}

type cachedChapterRow struct {
	idx         int
	title       string
	url         string
	cleanXHTML  []byte
	contentHash string
}

type cappedHashWriter struct {
	w     io.Writer
	h     interface{ Write([]byte) (int, error) }
	size  int64
	limit int64
}

func (c *cappedHashWriter) Write(p []byte) (int, error) {
	if c.size+int64(len(p)) > c.limit {
		return 0, apperr.TooLarge("serial: packaged book exceeds limit")
	}
	n, err := c.w.Write(p)
	c.size += int64(n)
	if n > 0 {
		_, _ = c.h.Write(p[:n])
	}
	return n, err
}

// buildAndPublishLibraryFile streams a packaged book to a temp file under the
// library dir (hashing and size-capping as it writes, fsync before publish),
// then publishes it to its content-addressed path without ever clobbering an
// existing file. created reports whether this call actually created dstPath
// (the only case callers may delete on TX rollback). Peak memory is one
// chapter plus writer buffers, independent of book size (F-20).
func (s *Service) buildAndPublishLibraryFile(ctx context.Context, workID, ext string, build func(w io.Writer) error) (bookHash, fullSHA, dstPath string, fileSize int64, created bool, err error) {
	if err := os.MkdirAll(s.libDir, 0o750); err != nil {
		return "", "", "", 0, false, err
	}
	tmpPath := filepath.Join(s.libDir, ".tmp-"+uuid.NewString())
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o640)
	if err != nil {
		return "", "", "", 0, false, err
	}
	cleanupTmp := func() { _ = os.Remove(tmpPath) }
	h256 := sha256.New()
	buf := bufio.NewWriterSize(tmp, 64<<10)
	cw := &cappedHashWriter{w: buf, h: h256, limit: MaxSerialFileBytes}
	if err := build(cw); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return "", "", "", 0, false, err
	}
	if err := buf.Flush(); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return "", "", "", 0, false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return "", "", "", 0, false, err
	}
	fileSize = cw.size
	fullSHA = hex.EncodeToString(h256.Sum(nil))
	bookHash, err = hash.PartialMD5(tmp, fileSize)
	if err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return "", "", "", 0, false, err
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		return "", "", "", 0, false, err
	}
	dstPath = s.libraryFilePath(bookHash, ext)

	reusableWork := false
	if existing, qerr := s.st.Q.GetLibraryBook(ctx, bookHash); qerr == nil {
		if workID == "" {
			reusableWork = true
		} else {
			if existing.WorkID != workID {
				cleanupTmp()
				return "", "", "", 0, false, apperr.Conflict("file hash already belongs to another work")
			}
			if existing.Size != fileSize {
				cleanupTmp()
				return "", "", "", 0, false, apperr.Conflict("partial MD5 collision: existing book has different file size")
			}
			if existing.FullSha256 != "" && existing.FullSha256 != fullSHA {
				cleanupTmp()
				return "", "", "", 0, false, apperr.Conflict("partial MD5 collision: existing book has different content")
			}
		}
	} else if !store.IsNotFound(qerr) {
		cleanupTmp()
		return "", "", "", 0, false, qerr
	}

	if info, statErr := os.Stat(dstPath); statErr == nil {
		cleanupTmp()
		if info.IsDir() {
			return "", "", "", 0, false, apperr.Conflict("library file path is a directory")
		}
		diskSHA, herr := fileSHA256(dstPath)
		if herr != nil {
			return "", "", "", 0, false, herr
		}
		if !reusableWork && diskSHA != fullSHA {
			return "", "", "", 0, false, apperr.Conflict("partial MD5 collision: existing file on disk has different content")
		}
		return bookHash, diskSHA, dstPath, fileSize, false, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		cleanupTmp()
		return "", "", "", 0, false, statErr
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		cleanupTmp()
		return "", "", "", 0, false, err
	}
	published, err := publishFileNoClobber(tmpPath, dstPath)
	if err != nil {
		cleanupTmp()
		return "", "", "", 0, false, err
	}
	if !published {
		diskSHA, herr := fileSHA256(dstPath)
		if herr != nil {
			return "", "", "", 0, false, herr
		}
		if !reusableWork && diskSHA != fullSHA {
			return "", "", "", 0, false, apperr.Conflict("partial MD5 collision: existing file on disk has different content")
		}
		fullSHA = diskSHA
	}
	return bookHash, fullSHA, dstPath, fileSize, published, nil
}

// publishFileNoClobber atomically moves tmp to dst only if dst does not already exist.
func publishFileNoClobber(tmp, dst string) (bool, error) {
	if err := os.Link(tmp, dst); err == nil {
		_ = os.Remove(tmp)
		return true, nil
	} else if errors.Is(err, os.ErrExist) {
		_ = os.Remove(tmp)
		return false, nil
	}
	// Hard links may be unsupported on some FUSE backends; publish via O_EXCL copy fallback.
	src, err := os.Open(tmp)
	if err != nil {
		return false, err
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if errors.Is(err, os.ErrExist) {
		_ = os.Remove(tmp)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		_ = os.Remove(tmp)
		return false, err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		_ = os.Remove(tmp)
		return false, err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		_ = os.Remove(tmp)
		return false, err
	}
	_ = os.Remove(tmp)
	return true, nil
}

// prepareCoverFile persists an optional cover image using the same work-sharded, content-addressed
// layout as library.Service so CoverFile lookups/ETags stay consistent across both ingests.
func (s *Service) prepareCoverFile(workID string, data []byte, mime string) (coverFile, coverHash string, created bool, err error) {
	if len(data) == 0 {
		return "", "", false, nil
	}
	sum := sha256.Sum256(data)
	coverHash = hex.EncodeToString(sum[:8])
	ext := coverFileExt(mime, data)
	workHex := strings.TrimPrefix(workID, "wk_")
	coverFile = workHex + "-" + coverHash + "." + ext
	dst := s.coverPath(coverFile)
	if _, statErr := os.Stat(dst); statErr == nil {
		return coverFile, coverHash, false, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", "", false, statErr
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return "", "", false, err
	}
	tmp := dst + ".tmp-" + uuid.NewString()[:8]
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return "", "", false, err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", "", false, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", "", false, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", "", false, err
	}
	published, err := publishFileNoClobber(tmp, dst)
	if err != nil {
		_ = os.Remove(tmp)
		return "", "", false, err
	}
	return coverFile, coverHash, published, nil
}

// loadWorkCover reads the existing work cover image so incremental serial
// rebuilds keep the cover embedded in the EPUB. Missing/oversized files are
// ignored (no cover).
func (s *Service) loadWorkCover(coverFile string) ([]byte, string) {
	if coverFile == "" {
		return nil, ""
	}
	data, err := os.ReadFile(s.coverPath(coverFile))
	if err != nil || len(data) == 0 || len(data) > packager.MaxCoverBytes {
		return nil, ""
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(coverFile), "."))
	mime := "image/jpeg"
	switch ext {
	case "png":
		mime = "image/png"
	case "gif":
		mime = "image/gif"
	case "webp":
		mime = "image/webp"
	}
	return data, mime
}

func coverFileExt(mime string, data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}):
		return "jpg"
	case bytes.HasPrefix(data, []byte("GIF8")):
		return "gif"
	case len(data) > 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "webp"
	}
	m := strings.ToLower(mime)
	switch {
	case strings.Contains(m, "png"):
		return "png"
	case strings.Contains(m, "webp"):
		return "webp"
	case strings.Contains(m, "gif"):
		return "gif"
	default:
		return "jpg"
	}
}

func groupUpdatedAtValue(shelf string, now int64) int64 {
	if shelf == "" {
		return 0
	}
	return now
}

// verifyExistingLibraryHashTx applies the same partialMD5 + size + full_sha256 409 conflict
// policy as library.Service inside the caller's write transaction.
func verifyExistingLibraryHashTx(ctx context.Context, tx *sql.Tx, workID, hash string, size int64, fullSHA, diskPath string) error {
	var existingWorkID, existingSHA string
	var existingSize int64
	err := tx.QueryRowContext(ctx, `SELECT work_id, size, full_sha256 FROM library_books WHERE hash = ?`, hash).
		Scan(&existingWorkID, &existingSize, &existingSHA)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if workID != "" && existingWorkID != workID {
		return apperr.Conflict("file hash already belongs to another work")
	}
	if existingSize != size {
		return apperr.Conflict("partial MD5 collision: existing book has different file size")
	}
	if existingSHA == "" {
		if _, statErr := os.Stat(diskPath); statErr == nil {
			diskSHA, herr := fileSHA256(diskPath)
			if herr != nil {
				return herr
			}
			if diskSHA != fullSHA {
				return apperr.Conflict("partial MD5 collision: existing book has different content")
			}
			if _, uerr := tx.ExecContext(ctx, `UPDATE library_books SET full_sha256 = ? WHERE hash = ? AND full_sha256 = ''`, fullSHA, hash); uerr != nil {
				return uerr
			}
		}
		return nil
	}
	if existingSHA != fullSHA {
		return apperr.Conflict("partial MD5 collision: existing book has different content")
	}
	return nil
}

func upsertSerialLibraryBookTx(ctx context.Context, tx *sql.Tx, workID, hash, origName, fnMD5 string, size int64, fullSHA, dstPath string, now int64) error {
	if err := verifyExistingLibraryHashTx(ctx, tx, workID, hash, size, fullSHA, dstPath); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
INSERT INTO library_books (
  hash, work_id, format, size, file_name, original_filename, filename_md5, full_sha256,
  created_at, updated_at
) VALUES (?, ?, 'EPUB', ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(hash) DO UPDATE SET
  size = excluded.size,
  full_sha256 = excluded.full_sha256,
  updated_at = excluded.updated_at,
  superseded_at = NULL
WHERE library_books.work_id = excluded.work_id`,
		hash, workID, size, hash+".epub", origName, fnMD5, fullSHA, now, now)
	if err != nil {
		return fmt.Errorf("serial: upsert library_book: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return apperr.Conflict("file hash already belongs to another work")
	}
	return nil
}

// migrateSerialVersionTx atomically switches a serial work's content-addressed hash and
// migrates every user-facing reference, recording the version and tombstoning old rows.
func migrateSerialVersionTx(ctx context.Context, tx *sql.Tx, workID, oldHash, newHash, metaHash string, chapterCount int, now int64) error {
	if _, err := tx.ExecContext(ctx, `
INSERT INTO book_versions (id, work_id, old_hash, new_hash, chapter_count, created_at)
VALUES (?, ?, ?, ?, ?, ?)`,
		uuid.NewString(), workID, oldHash, newHash, chapterCount, now); err != nil {
		return fmt.Errorf("serial: insert book_versions: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
UPDATE library_books SET superseded_at = ?, updated_at = ? WHERE hash = ? AND superseded_at IS NULL`,
		now, now, oldHash)
	if err != nil {
		return fmt.Errorf("serial: tombstone old library_book: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("serial: expected to tombstone exactly one old library_book %s, got %d", oldHash, n)
	}

	if _, err := tx.ExecContext(ctx, `UPDATE works SET primary_hash = ?, updated_at = ? WHERE id = ?`, newHash, now, workID); err != nil {
		return fmt.Errorf("serial: update work primary_hash: %w", err)
	}

	// Migrate books rows from old_hash -> new_hash for all live user bookshelves, tombstoning old_hash.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO books (
  user_id, book_hash, meta_hash, format, title, source_title, original_filename, author,
  group_id, group_name, group_updated_at, tags, progress, reading_status, reading_status_updated_at,
  cover_hash, cover_updated_at, page_count, metadata, metadata_updated_at,
  created_at, updated_at, deleted_at, uploaded_at, synced_at
)
SELECT
  user_id, ?, ?, 'EPUB', title, source_title, original_filename, author,
  group_id, group_name, group_updated_at, tags, progress, reading_status, reading_status_updated_at,
  cover_hash, cover_updated_at, page_count, metadata, metadata_updated_at,
  created_at, ?, NULL, uploaded_at, ?
FROM books WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash) DO UPDATE SET
  meta_hash=excluded.meta_hash, updated_at=excluded.updated_at, deleted_at=NULL, synced_at=excluded.synced_at`,
		newHash, metaHash, now, now, oldHash); err != nil {
		return fmt.Errorf("serial: migrate books: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE books SET deleted_at = ?, updated_at = ?, synced_at = ?, meta_hash = ? WHERE book_hash = ? AND deleted_at IS NULL`,
		now, now, now, metaHash, oldHash); err != nil {
		return fmt.Errorf("serial: tombstone old books: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE books SET meta_hash = ? WHERE book_hash IN (?, ?)`, metaHash, oldHash, newHash); err != nil {
		return fmt.Errorf("serial: update books meta_hash: %w", err)
	}

	// Migrate book_configs (reading progress / location / xpointer / view_settings) -> new_hash.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO book_configs (
  user_id, book_hash, meta_hash, location, xpointer, progress, rsvp_position,
  search_config, view_settings, tts_packs, created_at, updated_at, deleted_at
)
SELECT
  user_id, ?, ?, location, xpointer, progress, rsvp_position,
  search_config, view_settings, tts_packs, created_at, ?, NULL
FROM book_configs WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash) DO UPDATE SET
  meta_hash=excluded.meta_hash, location=excluded.location, xpointer=excluded.xpointer,
  progress=excluded.progress, updated_at=excluded.updated_at, deleted_at=NULL`,
		newHash, metaHash, now, oldHash); err != nil {
		return fmt.Errorf("serial: migrate book_configs: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE book_configs SET deleted_at = ?, updated_at = ? WHERE book_hash = ? AND deleted_at IS NULL`, now, now, oldHash); err != nil {
		return fmt.Errorf("serial: tombstone old book_configs: %w", err)
	}

	// Migrate book_notes (highlights / annotations with stable EPUB CFI) -> new_hash.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO book_notes (
  user_id, book_hash, id, meta_hash, type, cfi, xpointer0, xpointer1, page,
  text, style, color, note, global, ink, crosspoint, created_at, updated_at, deleted_at
)
SELECT
  user_id, ?, id, ?, type, cfi, xpointer0, xpointer1, page,
  text, style, color, note, global, ink, crosspoint, created_at, ?, NULL
FROM book_notes WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash, id) DO UPDATE SET
  meta_hash=excluded.meta_hash, cfi=excluded.cfi, text=excluded.text, note=excluded.note, updated_at=excluded.updated_at, deleted_at=NULL`,
		newHash, metaHash, now, oldHash); err != nil {
		return fmt.Errorf("serial: migrate book_notes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE book_notes SET deleted_at = ?, updated_at = ? WHERE book_hash = ? AND deleted_at IS NULL`, now, now, oldHash); err != nil {
		return fmt.Errorf("serial: tombstone old book_notes: %w", err)
	}

	// Work-level reading progress hash, KO sync links, and reading statistics references.
	if _, err := tx.ExecContext(ctx, `UPDATE user_work_states SET progress_book_hash = ? WHERE progress_book_hash = ?`, newHash, oldHash); err != nil {
		return fmt.Errorf("serial: migrate user_work_states progress_book_hash: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE kosync_links SET book_hash = ? WHERE book_hash = ?`, newHash, oldHash); err != nil {
		return fmt.Errorf("serial: migrate kosync_links: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO stat_books (user_id, book_hash, title, authors, updated_at, deleted_at)
SELECT user_id, ?, title, authors, updated_at, deleted_at
FROM stat_books WHERE book_hash = ?
ON CONFLICT(user_id, book_hash) DO UPDATE SET
  title = CASE WHEN excluded.title != '' THEN excluded.title ELSE stat_books.title END,
  authors = CASE WHEN excluded.authors != '' THEN excluded.authors ELSE stat_books.authors END,
  updated_at = MAX(stat_books.updated_at, excluded.updated_at),
  deleted_at = CASE WHEN stat_books.deleted_at IS NULL OR excluded.deleted_at IS NULL THEN NULL ELSE MIN(stat_books.deleted_at, excluded.deleted_at) END`,
		newHash, oldHash); err != nil {
		return fmt.Errorf("serial: migrate stat_books: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stat_books WHERE book_hash = ?`, oldHash); err != nil {
		return fmt.Errorf("serial: cleanup old stat_books: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO stat_pages (user_id, book_hash, page, start_time, duration, total_pages, ext, updated_at, deleted_at)
SELECT user_id, ?, page, start_time, duration, total_pages, ext, updated_at, deleted_at
FROM stat_pages WHERE book_hash = ?
ON CONFLICT(user_id, book_hash, page, start_time) DO UPDATE SET
  duration = MAX(stat_pages.duration, excluded.duration),
  total_pages = MAX(stat_pages.total_pages, excluded.total_pages),
  ext = COALESCE(excluded.ext, stat_pages.ext),
  updated_at = MAX(stat_pages.updated_at, excluded.updated_at),
  deleted_at = CASE WHEN stat_pages.deleted_at IS NULL OR excluded.deleted_at IS NULL THEN NULL ELSE MIN(stat_pages.deleted_at, excluded.deleted_at) END`,
		newHash, oldHash); err != nil {
		return fmt.Errorf("serial: migrate stat_pages: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stat_pages WHERE book_hash = ?`, oldHash); err != nil {
		return fmt.Errorf("serial: cleanup old stat_pages: %w", err)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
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
