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
	"hash/fnv"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"bookroom/internal/apperr"
	"bookroom/internal/blobstore"
	"bookroom/internal/hash"
	"bookroom/internal/legado"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/packager"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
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
	AuthorList   []string
	Description  string
	Language     string
	Publisher    string
	Published    string
	ISBN         string
	Webnovel     *model.WebnovelInfo
	SeedSource   string
	FieldSources map[string]string
	Tags         []string
	CoverBytes   []byte
	CoverMIME    string
	Format       string // "epub" (default, serial-capable) or "txt" (one-shot static snapshot only)
	Chapters     []ChapterInput
	ReplaceRules []legado.ReplaceRule
	OnProgress   func(done, total int) // optional progress callback during chapter purification/packaging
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
	// MaxDecompressedChapterBytes caps one stored/decompressed XHTML chapter payload.
	// Sized at 8x MaxChapterBytes (64 MiB) so worst-case 5x HTML entity escaping plus
	// paragraph markup on a valid 8 MiB chapter never trips the decompression guard.
	MaxDecompressedChapterBytes int64 = int64(MaxChapterBytes) * 8
	// MaxTotalChapterBytes caps cumulative raw chapter content per book.
	MaxTotalChapterBytes int64 = 256 << 20
	// MaxSerialFileBytes caps the packaged EPUB/TXT written to disk.
	MaxSerialFileBytes    int64 = 512 << 20
	maxChapterTitleBytes        = 16 << 10
	maxChapterURLBytes          = 8 << 10
	maxSanitizedNameBytes       = 120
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
		if strings.TrimSpace(ch.Content) == "" {
			return apperr.BadRequest("serial: chapter content must not be empty")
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
		payload := ch.compressedXHTML
		rawLen := ch.rawLen
		if payload == nil {
			rawLen = len(ch.cleanXHTML)
			payload = CompressChapterPayload(ch.cleanXHTML)
		}
		if int64(rawLen) > MaxDecompressedChapterBytes {
			return apperr.TooLarge("serial: formatted chapter exceeds safety cap")
		}
		if _, err := stmt.ExecContext(ctx, workID, ch.idx, ch.title, ch.url, payload, ch.contentHash); err != nil {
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
	st             *store.Store
	blobs          blobstore.Store
	dataDir        string
	libDir         string
	coverDir       string
	tmpDir         string
	hotCache       *library.HotCache
	autoScrape     bool
	onScrapeQueued func()

	// TestHookFailBeforeCommit lets tests inject a simulated SQLite TX failure AFTER the
	// new EPUB3 has been published to storage, verifying orphan-file cleanup.
	TestHookFailBeforeCommit func() error

	workLocks     keyedMutex
	bookLocks     [256]sync.Mutex // hash-sharded locks serializing concurrent publishes/cleanups on the same bookHash (strictly after workLocks)
	repairRunning atomic.Bool
}

func (s *Service) lockBookHash(bookHash string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(bookHash))
	mu := &s.bookLocks[h.Sum32()%uint32(len(s.bookLocks))]
	mu.Lock()
	unlockShared := library.LockBookHash(bookHash)
	return func() {
		unlockShared()
		mu.Unlock()
	}
}

// New creates a serial Service writing physical books under filepath.Join(dataDir, "library").
func New(st *store.Store, dataDir string) *Service {
	blobs, _ := blobstore.NewLocal(dataDir)
	return &Service{
		st:       st,
		blobs:    blobs,
		dataDir:  dataDir,
		libDir:   filepath.Join(dataDir, "library"),
		coverDir: filepath.Join(dataDir, "covers"),
		tmpDir:   filepath.Join(dataDir, "tmp"),
	}
}

// ConfigureBlobStore attaches the shared object storage backend (local or S3).
func (s *Service) ConfigureBlobStore(blobs blobstore.Store) {
	if s != nil && blobs != nil {
		s.blobs = blobs
	}
}

func (s *Service) blobStore() blobstore.Store {
	if s.blobs != nil {
		return s.blobs
	}
	b, _ := blobstore.NewLocal(s.dataDir)
	return b
}

func (s *Service) isRemoteStorage() bool {
	return s != nil && s.blobs != nil && s.blobs.Backend() == blobstore.BackendS3
}

func (s *Service) deleteBlobBestEffort(key string) {
	if s == nil || key == "" {
		return
	}
	b := s.blobStore()
	if b == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := b.Delete(ctx, key); err != nil {
		slog.Warn("serial: best-effort blob delete failed", "key", key, "err", err)
	}
}

func (s *Service) sha256Blob(ctx context.Context, key string) (string, error) {
	b := s.blobStore()
	if b == nil {
		return "", errors.New("serial: blob store not initialized")
	}
	rc, _, err := b.Open(ctx, key)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ConfigureHotCache attaches a shared local SSD download cache for newly packaged books.
func (s *Service) ConfigureHotCache(hc *library.HotCache) {
	if s != nil {
		s.hotCache = hc
	}
}

// ConfigureAutoScrape enables background scrape job queueing and wake notifications on serial ingest.
func (s *Service) ConfigureAutoScrape(enabled bool, wake func()) {
	if s != nil {
		s.autoScrape = enabled
		s.onScrapeQueued = wake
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

	cleanAuthors := library.NormalizeAuthors(in.AuthorList, in.Author, in.Title, "")
	displayAuthor := strings.Join(cleanAuthors, ", ")
	if cleanAuthors == nil {
		cleanAuthors = []string{}
	}
	cleanTags := make([]string, 0, len(in.Tags))
	for _, t := range in.Tags {
		if !library.IsPlaceholderTag(t) {
			cleanTags = append(cleanTags, strings.TrimSpace(t))
		}
	}
	langStored := library.NormalizeLanguageTag(in.Language)
	epubLang := langStored
	if epubLang == "" {
		epubLang = "zh-CN"
	}
	isbnNorm := ""
	if norm, ok := library.NormalizeISBN(in.ISBN); ok {
		isbnNorm = norm
	}

	workSeed := uuid.NewString()
	workIDSum := md5.Sum([]byte(workSeed))
	workID := "wk_" + hex.EncodeToString(workIDSum[:])
	identifier := StableIdentifier(workID)
	metaHash := ComputeMetaHash(in.Title, displayAuthor, identifier)

	var (
		ext       string
		cachedChs []cachedChapterRow
		isSerial  bool
		pub       publishedLibraryFile
		err       error
	)

	// Stream the packaged book to a temp file (hashing as we go) instead of
	// holding input + XHTML slice + EPUB buffer + fileBytes copies (F-20).
	// Chapters are purified (replace rules) + formatted + compressed in bounded
	// sliding parallel batches so multi-core servers pack long novels ~6-8x faster
	// while keeping peak uncompressed memory tightly bounded.
	titlePlan := legado.CompileReplacePlan(in.ReplaceRules, true, in.SourceScope)
	contentPlan := legado.CompileReplacePlan(in.ReplaceRules, false, in.SourceScope)
	if format == "TXT" {
		ext = "txt"
		isSerial = false
		prep := newChapterBatchPreparer(ctx, in.Chapters, 0, titlePlan, contentPlan, false, in.OnProgress)
		pub, err = s.buildAndPublishLibraryFile(ctx, "", ext, func(w io.Writer) error {
			return packager.WriteStaticTXTStream(ctx, w, packager.EPUBMeta{
				Title: in.Title, Author: displayAuthor, Description: in.Description,
			}, func() (packager.TXTChapter, bool, error) {
				pc, ok, perr := prep.next()
				if !ok || perr != nil {
					return packager.TXTChapter{}, ok, perr
				}
				return packager.TXTChapter{Title: pc.title, Content: pc.cleanText}, true, nil
			})
		})
	} else {
		ext = "epub"
		isSerial = true
		cachedChs = make([]cachedChapterRow, 0, len(in.Chapters))
		prep := newChapterBatchPreparer(ctx, in.Chapters, 0, titlePlan, contentPlan, true, in.OnProgress)
		pub, err = s.buildAndPublishLibraryFile(ctx, "", ext, func(w io.Writer) error {
			return packager.WriteReproducibleEPUBStream(ctx, w, packager.EPUBMeta{
				Identifier: identifier, Title: in.Title, Author: displayAuthor, Authors: cleanAuthors,
				Description: in.Description, Language: epubLang, Publisher: in.Publisher,
				Published: in.Published, ISBN: isbnNorm, Tags: cleanTags,
				CoverBytes: in.CoverBytes, CoverMIME: in.CoverMIME,
				ChapterCount: len(in.Chapters),
			}, func() (packager.EPUBChapter, bool, error) {
				pc, ok, perr := prep.next()
				if !ok || perr != nil {
					return packager.EPUBChapter{}, ok, perr
				}
				cachedChs = append(cachedChs, cachedChapterRow{
					idx:             pc.idx,
					title:           pc.title,
					url:             pc.url,
					compressedXHTML: pc.compressedXHTML,
					rawLen:          len(pc.cleanXHTML),
					contentHash:     pc.contentHash,
				})
				return packager.EPUBChapter{Index: pc.idx, Title: pc.title, CleanXHTML: pc.cleanXHTML}, true, nil
			})
		})
	}
	if err != nil {
		return IngestResult{}, err
	}
	bookHash := pub.bookHash
	fullSHA := pub.fullSHA
	dstPath := pub.dstPath
	fileSize := pub.fileSize
	createdFile := pub.created
	lockedWorkID := pub.lockedWorkID
	unlockWork := pub.unlockWork
	unlockBook := pub.unlockBook
	defer func() {
		if unlockBook != nil {
			unlockBook()
		}
		if unlockWork != nil {
			unlockWork()
		}
	}()
	cleanupNewFiles := func() {
		if createdFile {
			s.deleteBlobBestEffort(blobstore.BookKey(bookHash, bookHash+"."+ext))
		}
	}

	coverFile, coverHash, createdCover, err := s.prepareCoverFileCtx(ctx, workID, in.CoverBytes, in.CoverMIME)
	if err != nil {
		cleanupNewFiles()
		return IngestResult{}, err
	}
	if createdCover {
		prevCleanup := cleanupNewFiles
		coverKey := blobstore.CoverKey(coverFile)
		cleanupNewFiles = func() {
			prevCleanup()
			s.deleteBlobBestEffort(coverKey)
		}
	}

	now := time.Now().UnixMilli()
	authorsJSONBytes, _ := json.Marshal(cleanAuthors)
	authorsJSON := string(authorsJSONBytes)
	tagsJSONBytes, _ := json.Marshal(cleanTags)
	tagsJSON := string(tagsJSONBytes)
	var webnovelPtr *string
	if in.Webnovel != nil {
		wb, _ := json.Marshal(in.Webnovel)
		webnovelPtr = new(string(wb))
	}
	seedSrc := strings.TrimSpace(in.SeedSource)
	if seedSrc == "" {
		if in.SourceID != "" {
			seedSrc = "discover:" + in.SourceID
		} else {
			seedSrc = "discover"
		}
	}
	fsMap := map[string]string{}
	for k, v := range in.FieldSources {
		if k != "" && v != "" {
			fsMap[k] = v
		}
	}
	setDefaultFS := func(field model.MetadataField, present bool) {
		if present && fsMap[string(field)] == "" {
			fsMap[string(field)] = seedSrc
		}
	}
	setDefaultFS(model.MetadataFieldTitle, strings.TrimSpace(in.Title) != "")
	setDefaultFS(model.MetadataFieldAuthors, len(cleanAuthors) > 0)
	setDefaultFS(model.MetadataFieldDescription, strings.TrimSpace(in.Description) != "")
	setDefaultFS(model.MetadataFieldLanguage, langStored != "")
	setDefaultFS(model.MetadataFieldPublisher, strings.TrimSpace(in.Publisher) != "")
	setDefaultFS(model.MetadataFieldPublished, strings.TrimSpace(in.Published) != "")
	setDefaultFS(model.MetadataFieldIsbn, isbnNorm != "")
	setDefaultFS(model.MetadataFieldTags, len(cleanTags) > 0)
	setDefaultFS(model.MetadataFieldCover, coverFile != "")
	setDefaultFS(model.MetadataFieldWorkType, true)
	origName := sanitizeFileName(in.Title) + "." + ext
	fnMD5Sum := md5.Sum([]byte(origName))
	fnMD5 := hex.EncodeToString(fnMD5Sum[:])

	// Serialize reuseWork against concurrent AppendChapters / RebuildAllChapters / IngestBook
	// by acquiring the target work's per-work lock whenever this content hash already exists.
	var (
		tx           *sql.Tx
		committed    bool
		reuseWork    bool
		projWork     db.Work
		queuedScrape bool
		resultChCnt  = len(in.Chapters)
		addedChCnt   = len(in.Chapters)
	)
	for attempt := 0; attempt < 2; attempt++ {
		tx, err = s.st.W.BeginTx(ctx, nil)
		if err != nil {
			cleanupNewFiles()
			return IngestResult{}, err
		}
		var existingWorkID string
		var supersededAt sql.NullInt64
		lookupErr := tx.QueryRowContext(ctx, `SELECT work_id, superseded_at FROM library_books WHERE hash = ? LIMIT 1`, bookHash).Scan(&existingWorkID, &supersededAt)
		if lookupErr == nil && existingWorkID != lockedWorkID {
			_ = tx.Rollback()
			// Preserve canonical lock order (workLocks -> bookLocks) when switching workLock.
			if unlockBook != nil {
				unlockBook()
				unlockBook = nil
			}
			if unlockWork != nil {
				unlockWork()
			}
			unlockWork = s.workLocks.lock(existingWorkID)
			lockedWorkID = existingWorkID
			unlockBook = s.lockBookHash(bookHash)
			continue
		}
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			_ = tx.Rollback()
			cleanupNewFiles()
			return IngestResult{}, fmt.Errorf("serial: lookup library_book: %w", lookupErr)
		}
		reuseWork = lookupErr == nil
		break
	}
	defer func() {
		if !committed && tx != nil {
			_ = tx.Rollback()
			cleanupNewFiles()
		}
	}()

	var postCommitDeleteKeys []string
	if reuseWork {
		var existingWorkID string
		var supersededAt sql.NullInt64
		if lerr := tx.QueryRowContext(ctx, `SELECT work_id, superseded_at FROM library_books WHERE hash = ? LIMIT 1`, bookHash).Scan(&existingWorkID, &supersededAt); lerr != nil {
			return IngestResult{}, fmt.Errorf("serial: reload reused library_book: %w", lerr)
		}
		workID = existingWorkID
		qTx := db.New(tx)
		wRow, werr := qTx.GetWork(ctx, workID)
		if werr != nil {
			return IngestResult{}, fmt.Errorf("serial: load reused work: %w", werr)
		}
		incomingMeta := &library.Metadata{
			Title:       strings.TrimSpace(in.Title),
			Authors:     cleanAuthors,
			Description: strings.TrimSpace(in.Description),
			Publisher:   strings.TrimSpace(in.Publisher),
			Published:   strings.TrimSpace(in.Published),
			Language:    langStored,
			ISBN:        isbnNorm,
			Tags:        cleanTags,
			WorkType:    model.WorkTypeWebnovel,
			Webnovel:    in.Webnovel,
		}
		changed, adoptedCover, wnChanged := mergeSerialWorkRow(&wRow, incomingMeta, coverFile, coverHash, seedSrc, fsMap)
		if createdCover && !adoptedCover && coverFile != "" && wRow.CoverFile != coverFile {
			// Defer unused cover deletion until strictly after tx.Commit() so we never hold
			// the SQLite write lock across S3 network I/O (and rollback still cleans it up).
			postCommitDeleteKeys = append(postCommitDeleteKeys, blobstore.CoverKey(coverFile))
		}
		if changed || wnChanged {
			wRow.UpdatedAt = now
			if err := qTx.UpdateWorkMetadata(ctx, db.UpdateWorkMetadataParams{
				PrimaryHash: wRow.PrimaryHash, PinnedHash: wRow.PinnedHash,
				Title: wRow.Title, Authors: wRow.Authors, NormTitle: wRow.NormTitle, NormAuthor: wRow.NormAuthor,
				Series: wRow.Series, SeriesIndex: wRow.SeriesIndex, Description: wRow.Description,
				Publisher: wRow.Publisher, Published: wRow.Published, Language: wRow.Language,
				Isbn: wRow.Isbn, Tags: wRow.Tags, WorkType: wRow.WorkType, Webnovel: wRow.Webnovel,
				CoverFile: wRow.CoverFile, CoverHash: wRow.CoverHash, LockedFields: wRow.LockedFields,
				MetadataSource: wRow.MetadataSource, FieldSources: wRow.FieldSources, UpdatedAt: now, ID: wRow.ID,
			}); err != nil {
				return IngestResult{}, fmt.Errorf("serial: update reused work: %w", err)
			}
			var covMode int64
			var covHashArg *string
			var covAtArg *int64
			if adoptedCover && wRow.CoverHash != "" {
				covMode = 1
				covHashArg = new(wRow.CoverHash)
				covAtArg = new(now)
			}
			var wAuthors []string
			_ = json.Unmarshal([]byte(wRow.Authors), &wAuthors)
			if err := qTx.PropagateWorkMetadata(ctx, db.PropagateWorkMetadataParams{
				Title:          wRow.Title,
				Author:         strings.Join(wAuthors, ", "),
				Tags:           new(wRow.Tags),
				Metadata:       new(serialReadestWorkMeta(&wRow)),
				Now:            new(now),
				CoverMode:      covMode,
				CoverHash:      covHashArg,
				CoverUpdatedAt: covAtArg,
				SyncedAt:       now,
				WorkID:         wRow.ID,
			}); err != nil {
				return IngestResult{}, fmt.Errorf("serial: propagate reused work: %w", err)
			}
		}

		var existingSrcID, existingBookURL string
		var existingChCount int
		hasSerialSource := false
		serr := tx.QueryRowContext(ctx, `SELECT source_id, book_url, chapter_count FROM serial_sources WHERE work_id = ? LIMIT 1`, workID).
			Scan(&existingSrcID, &existingBookURL, &existingChCount)
		switch {
		case serr == nil:
			hasSerialSource = true
		case errors.Is(serr, sql.ErrNoRows):
			hasSerialSource = false
		default:
			return IngestResult{}, fmt.Errorf("serial: check serial_sources: %w", serr)
		}

		if supersededAt.Valid {
			// Matched a superseded historical revision: attach the caller to the work's current
			// active primary revision and NEVER overwrite live serial_sources.
			if wRow.PrimaryHash != "" && wRow.PrimaryHash != bookHash {
				var liveFmt string
				if ferr := tx.QueryRowContext(ctx, `SELECT format FROM library_books WHERE hash = ? AND superseded_at IS NULL`, wRow.PrimaryHash).Scan(&liveFmt); ferr == nil {
					bookHash = wRow.PrimaryHash
					format = liveFmt
					dstPath = s.libraryFilePath(bookHash, strings.ToLower(liveFmt))
				}
			}
			isSerial = hasSerialSource
			if hasSerialSource {
				resultChCnt = existingChCount
				addedChCnt = 0
			}
		} else if hasSerialSource {
			// Live serial work: never let another source hijack serial_sources.source_id / book_url.
			if format == "EPUB" && in.SourceID != "" && in.BookURL != "" &&
				existingSrcID == in.SourceID && existingBookURL == in.BookURL {
				if _, uerr := tx.ExecContext(ctx, `
UPDATE serial_sources
SET toc_url = CASE WHEN toc_url = '' AND ? != '' THEN ? ELSE toc_url END,
    last_checked_at = ?
WHERE work_id = ?`, in.TocURL, in.TocURL, now, workID); uerr != nil {
					return IngestResult{}, fmt.Errorf("serial: refresh serial_sources: %w", uerr)
				}
			}
			isSerial = true
			resultChCnt = existingChCount
			addedChCnt = 0
		} else if format == "EPUB" && in.SourceID != "" && in.BookURL != "" && len(cachedChs) > 0 {
			// Static EPUB work being promoted to a serial: populate BOTH serial_sources and
			// serial_chapters atomically so chapter_count never diverges from COUNT(serial_chapters).
			var cachedCount int
			if cerr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM serial_chapters WHERE work_id = ?`, workID).Scan(&cachedCount); cerr != nil {
				return IngestResult{}, fmt.Errorf("serial: count existing serial_chapters: %w", cerr)
			}
			if cachedCount == 0 {
				if err := insertCachedChapters(ctx, tx, workID, cachedChs); err != nil {
					return IngestResult{}, err
				}
				cachedCount = len(cachedChs)
			}
			if _, serr := tx.ExecContext(ctx, `
INSERT INTO serial_sources (work_id, source_id, book_url, toc_url, chapter_count, last_checked_at, last_updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
				workID, in.SourceID, in.BookURL, in.TocURL, cachedCount, now, now); serr != nil {
				return IngestResult{}, fmt.Errorf("serial: insert serial_sources: %w", serr)
			}
			isSerial = true
			resultChCnt = cachedCount
			addedChCnt = 0
		} else {
			isSerial = false
		}

		projWork = wRow
		var projAuthors []string
		_ = json.Unmarshal([]byte(wRow.Authors), &projAuthors)
		metaHash = ComputeMetaHash(wRow.Title, strings.Join(projAuthors, ", "), StableIdentifier(workID))
	}

	if !reuseWork {
		if err := s.verifyExistingLibraryHashTx(ctx, tx, workID, bookHash, fileSize, fullSHA); err != nil {
			return IngestResult{}, err
		}

		projWork = db.Work{
			ID:             workID,
			PrimaryHash:    bookHash,
			Title:          in.Title,
			Authors:        authorsJSON,
			NormTitle:      store.NormWorkTitle(in.Title),
			NormAuthor:     store.NormWorkAuthorsJSON(authorsJSON),
			Description:    in.Description,
			Publisher:      in.Publisher,
			Published:      in.Published,
			Language:       langStored,
			Isbn:           isbnNorm,
			Tags:           tagsJSON,
			WorkType:       string(model.WorkTypeWebnovel),
			Webnovel:       webnovelPtr,
			CoverFile:      coverFile,
			CoverHash:      coverHash,
			LockedFields:   "[]",
			MetadataSource: seedSrc,
			FieldSources:   library.EncodeFieldSources(fsMap),
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO works (
  id, primary_hash, title, authors, norm_title, norm_author, description,
  publisher, published, language, isbn, tags, work_type, webnovel,
  metadata_source, field_sources, cover_file, cover_hash, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'webnovel', ?, ?, ?, ?, ?, ?, ?)`,
			projWork.ID, projWork.PrimaryHash, projWork.Title, projWork.Authors, projWork.NormTitle, projWork.NormAuthor, projWork.Description,
			projWork.Publisher, projWork.Published, projWork.Language, projWork.Isbn, projWork.Tags, projWork.Webnovel,
			projWork.MetadataSource, projWork.FieldSources, projWork.CoverFile, projWork.CoverHash, now, now)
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
		var projAuthors []string
		_ = json.Unmarshal([]byte(projWork.Authors), &projAuthors)
		projAuthorStr := strings.Join(projAuthors, ", ")
		var projCovHash any
		var projCovAt any
		if projWork.CoverHash != "" {
			projCovHash = projWork.CoverHash
			projCovAt = now
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO books (
  user_id, book_hash, meta_hash, format, title, original_filename, author,
  tags, cover_hash, cover_updated_at, metadata, metadata_updated_at,
  group_id, group_name, group_updated_at, created_at, updated_at, synced_at, deleted_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
ON CONFLICT(user_id, book_hash) DO UPDATE SET
  meta_hash = excluded.meta_hash,
  format = excluded.format,
  title = excluded.title,
  original_filename = excluded.original_filename,
  author = excluded.author,
  tags = excluded.tags,
  cover_hash = COALESCE(excluded.cover_hash, books.cover_hash),
  cover_updated_at = COALESCE(excluded.cover_updated_at, books.cover_updated_at),
  metadata = excluded.metadata,
  metadata_updated_at = excluded.metadata_updated_at,
  group_id = COALESCE(excluded.group_id, books.group_id),
  group_name = COALESCE(excluded.group_name, books.group_name),
  group_updated_at = COALESCE(excluded.group_updated_at, books.group_updated_at),
  updated_at = excluded.updated_at,
  synced_at = excluded.synced_at,
  deleted_at = NULL`,
			in.UserID, bookHash, metaHash, format, projWork.Title, origName, projAuthorStr,
			projWork.Tags, projCovHash, projCovAt, serialReadestWorkMeta(&projWork), now,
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
  group_name = CASE WHEN excluded.group_name != '' THEN excluded.group_name ELSE user_work_states.group_name END,
  group_updated_at = CASE WHEN excluded.group_name != '' THEN excluded.group_updated_at ELSE user_work_states.group_updated_at END,
  updated_at = excluded.updated_at`,
			in.UserID, workID, shelf, groupUpdatedAtValue(shelf, now), now)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: upsert user work state: %w", err)
		}
	}

	if s.autoScrape && library.HasCoreMetadataGaps(&projWork) {
		if _, qerr := tx.ExecContext(ctx, `
INSERT INTO scrape_jobs (work_id, status, attempts, next_run_at, last_error, updated_at)
VALUES (?, 'pending', 0, ?, '', ?)
ON CONFLICT (work_id) DO UPDATE SET
  status = 'pending',
  attempts = CASE WHEN scrape_jobs.status IN ('pending', 'failed') THEN scrape_jobs.attempts ELSE 0 END,
  next_run_at = excluded.next_run_at,
  last_error = CASE WHEN scrape_jobs.status = 'failed' THEN scrape_jobs.last_error ELSE '' END,
  updated_at = excluded.updated_at`, workID, now, now); qerr != nil {
			return IngestResult{}, fmt.Errorf("serial: enqueue scrape: %w", qerr)
		}
		queuedScrape = true
	}

	if !reuseWork && isSerial {
		initialCount := len(cachedChs)
		firstChunk := cachedChs
		var extraChunks [][]cachedChapterRow
		if len(cachedChs) > serialChaptersBatchSize {
			initialCount = 0
			firstChunk = cachedChs[:serialChaptersBatchSize]
			for start := serialChaptersBatchSize; start < len(cachedChs); start += serialChaptersBatchSize {
				extraChunks = append(extraChunks, cachedChs[start:min(start+serialChaptersBatchSize, len(cachedChs))])
			}
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO serial_sources (work_id, source_id, book_url, toc_url, chapter_count, last_checked_at, last_updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
			workID, in.SourceID, in.BookURL, in.TocURL, initialCount, now, now)
		if err != nil {
			return IngestResult{}, fmt.Errorf("serial: insert serial_sources: %w", err)
		}
		if err := insertCachedChapters(ctx, tx, workID, firstChunk); err != nil {
			return IngestResult{}, err
		}
		if len(extraChunks) > 0 {
			if err := tx.Commit(); err != nil {
				return IngestResult{}, err
			}
			cleanupCommittedWork := func() {
				cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				ctxTx, terr := s.st.W.BeginTx(cctx, nil)
				if terr != nil {
					return
				}
				ok := true
				exec := func(q string, args ...any) {
					if !ok {
						return
					}
					if _, err := ctxTx.ExecContext(cctx, q, args...); err != nil {
						ok = false
					}
				}
				if in.UserID != "" {
					exec(`DELETE FROM books WHERE user_id = ? AND book_hash = ?`, in.UserID, bookHash)
				}
				exec(`DELETE FROM user_work_states WHERE work_id = ?`, workID)
				exec(`DELETE FROM scrape_jobs WHERE work_id = ?`, workID)
				exec(`DELETE FROM serial_chapters WHERE work_id = ?`, workID)
				exec(`DELETE FROM serial_sources WHERE work_id = ?`, workID)
				exec(`DELETE FROM book_versions WHERE work_id = ?`, workID)
				exec(`DELETE FROM library_books WHERE work_id = ?`, workID)
				exec(`DELETE FROM works WHERE id = ?`, workID)
				if !ok {
					_ = ctxTx.Rollback()
					return
				}
				if err := ctxTx.Commit(); err != nil {
					return
				}
				cleanupNewFiles()
			}
			for _, chunk := range extraChunks {
				btx, berr := s.st.W.BeginTx(ctx, nil)
				if berr != nil {
					cleanupCommittedWork()
					return IngestResult{}, berr
				}
				if ierr := insertCachedChapters(ctx, btx, workID, chunk); ierr != nil {
					_ = btx.Rollback()
					cleanupCommittedWork()
					return IngestResult{}, ierr
				}
				if cerr := btx.Commit(); cerr != nil {
					cleanupCommittedWork()
					return IngestResult{}, cerr
				}
			}
			ftx, ferr := s.st.W.BeginTx(ctx, nil)
			if ferr != nil {
				cleanupCommittedWork()
				return IngestResult{}, ferr
			}
			if _, ferr := ftx.ExecContext(ctx, `UPDATE serial_sources SET chapter_count = ? WHERE work_id = ?`, len(cachedChs), workID); ferr != nil {
				_ = ftx.Rollback()
				cleanupCommittedWork()
				return IngestResult{}, ferr
			}
			if s.TestHookFailBeforeCommit != nil {
				if herr := s.TestHookFailBeforeCommit(); herr != nil {
					_ = ftx.Rollback()
					cleanupCommittedWork()
					return IngestResult{}, herr
				}
			}
			if ferr := ftx.Commit(); ferr != nil {
				cleanupCommittedWork()
				return IngestResult{}, ferr
			}
			committed = true
			if queuedScrape && s.onScrapeQueued != nil {
				s.onScrapeQueued()
			}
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
	for _, k := range postCommitDeleteKeys {
		s.deleteBlobBestEffort(k)
	}
	if queuedScrape && s.onScrapeQueued != nil {
		s.onScrapeQueued()
	}

	return IngestResult{
		WorkID:       workID,
		Hash:         bookHash,
		MetaHash:     metaHash,
		Format:       format,
		ChapterCount: resultChCnt,
		AddedCount:   addedChCnt,
		IsSerial:     isSerial,
		FilePath:     dstPath,
	}, nil
}

func mergeSerialWorkRow(w *db.Work, in *library.Metadata, coverFile, coverHash, seedSrc string, incomingFS map[string]string) (changed, adoptedCover, wnChanged bool) {
	locked := map[model.MetadataField]bool{}
	var lf []model.MetadataField
	if json.Unmarshal([]byte(w.LockedFields), &lf) == nil {
		for _, f := range lf {
			locked[f] = true
		}
	}
	fs := library.DecodeFieldSources(w.FieldSources)
	setFieldProv := func(f model.MetadataField) {
		src := incomingFS[string(f)]
		if src == "" {
			src = seedSrc
		}
		if src != "" {
			fs[string(f)] = src
		}
	}
	if !locked[model.MetadataFieldTitle] && library.IsPlaceholderTitle(w.Title) && in.Title != "" {
		w.Title = in.Title
		w.NormTitle = store.NormWorkTitle(w.Title)
		setFieldProv(model.MetadataFieldTitle)
		changed = true
	}
	if !locked[model.MetadataFieldAuthors] && len(in.Authors) > 0 {
		var curAuthors []string
		_ = json.Unmarshal([]byte(w.Authors), &curAuthors)
		hasValidCur := false
		for _, a := range curAuthors {
			if !library.IsPlaceholderAuthorForBook(a, w.Title, "") {
				hasValidCur = true
				break
			}
		}
		if !hasValidCur {
			b, _ := json.Marshal(in.Authors)
			w.Authors = string(b)
			w.NormAuthor = store.NormWorkAuthorsJSON(w.Authors)
			setFieldProv(model.MetadataFieldAuthors)
			changed = true
		}
	}
	if !locked[model.MetadataFieldDescription] && strings.TrimSpace(w.Description) == "" && in.Description != "" {
		w.Description = in.Description
		setFieldProv(model.MetadataFieldDescription)
		changed = true
	}
	if !locked[model.MetadataFieldPublisher] && strings.TrimSpace(w.Publisher) == "" && in.Publisher != "" {
		w.Publisher = in.Publisher
		setFieldProv(model.MetadataFieldPublisher)
		changed = true
	}
	if !locked[model.MetadataFieldPublished] && strings.TrimSpace(w.Published) == "" && in.Published != "" {
		w.Published = in.Published
		setFieldProv(model.MetadataFieldPublished)
		changed = true
	}
	if !locked[model.MetadataFieldLanguage] && strings.TrimSpace(w.Language) == "" && in.Language != "" {
		w.Language = in.Language
		setFieldProv(model.MetadataFieldLanguage)
		changed = true
	}
	if !locked[model.MetadataFieldIsbn] && strings.TrimSpace(w.Isbn) == "" && in.ISBN != "" {
		w.Isbn = in.ISBN
		setFieldProv(model.MetadataFieldIsbn)
		changed = true
	}
	if !locked[model.MetadataFieldTags] && len(in.Tags) > 0 {
		var curTags []string
		_ = json.Unmarshal([]byte(w.Tags), &curTags)
		hasValidTag := false
		for _, t := range curTags {
			if !library.IsPlaceholderTag(t) {
				hasValidTag = true
				break
			}
		}
		if !hasValidTag {
			b, _ := json.Marshal(in.Tags)
			w.Tags = string(b)
			setFieldProv(model.MetadataFieldTags)
			changed = true
		}
	}
	if !locked[model.MetadataFieldCover] && strings.TrimSpace(w.CoverFile) == "" && coverFile != "" {
		w.CoverFile = coverFile
		w.CoverHash = coverHash
		setFieldProv(model.MetadataFieldCover)
		adoptedCover = true
		changed = true
	}
	if in.Webnovel != nil && (w.Webnovel == nil || strings.TrimSpace(*w.Webnovel) == "" || *w.Webnovel == "{}") {
		wb, _ := json.Marshal(in.Webnovel)
		w.Webnovel = new(string(wb))
		wnChanged = true
	}
	if changed {
		w.FieldSources = library.EncodeFieldSources(fs)
		if seedSrc != "" && w.MetadataSource == "" {
			w.MetadataSource = seedSrc
		}
	}
	return changed, adoptedCover, wnChanged
}

func serialReadestWorkMeta(w *db.Work) string {
	var authors, tags []string
	_ = json.Unmarshal([]byte(w.Authors), &authors)
	_ = json.Unmarshal([]byte(w.Tags), &tags)
	m := map[string]any{
		"title":       w.Title,
		"author":      strings.Join(authors, ", "),
		"description": w.Description,
		"publisher":   w.Publisher,
		"published":   w.Published,
		"language":    w.Language,
		"isbn":        w.Isbn,
		"tags":        tags,
	}
	b, _ := json.Marshal(m)
	return string(b)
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
	var title, authorsJSON, desc, tagsJSON, coverFile, lang, publisher, published, isbn string
	err := s.st.R.QueryRowContext(ctx, `
SELECT w.title, w.authors, w.description, w.tags, COALESCE(w.cover_file, ''),
       COALESCE(w.language, ''), COALESCE(w.publisher, ''), COALESCE(w.published, ''), COALESCE(w.isbn, '')
FROM works w
JOIN serial_sources s ON s.work_id = w.id
WHERE w.id = ?`, workID).Scan(&title, &authorsJSON, &desc, &tagsJSON, &coverFile, &lang, &publisher, &published, &isbn)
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
	epubLang := strings.TrimSpace(lang)
	if epubLang == "" {
		epubLang = "zh-CN"
	}
	coverBytes, coverMIME, err := s.loadWorkCover(ctx, coverFile)
	if err != nil {
		return IngestResult{}, err
	}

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
	titlePlan := legado.CompileReplacePlan(replaceRules, true, sourceScope)
	contentPlan := legado.CompileReplacePlan(replaceRules, false, sourceScope)
	prep := newChapterBatchPreparer(ctx, newChapters, baseIdx, titlePlan, contentPlan, true, nil)
	pub, err := s.buildAndPublishLibraryFile(ctx, workID, "epub", func(w io.Writer) error {
		return packager.WriteReproducibleEPUBStream(ctx, w, packager.EPUBMeta{
			Identifier: identifier, Title: title, Author: author, Authors: authors,
			Description: desc, Language: epubLang, Publisher: publisher, Published: published, ISBN: isbn,
			Tags: tags, CoverBytes: coverBytes, CoverMIME: coverMIME,
			ChapterCount: totalChapters,
		}, func() (packager.EPUBChapter, bool, error) {
			if rows.Next() {
				var idx int
				var chTitle string
				var xhtml []byte
				if err := rows.Scan(&idx, &chTitle, &xhtml); err != nil {
					return packager.EPUBChapter{}, false, err
				}
				decoded, derr := DecompressChapterPayload(xhtml)
				if derr != nil {
					return packager.EPUBChapter{}, false, derr
				}
				return packager.EPUBChapter{Index: idx, Title: chTitle, CleanXHTML: decoded}, true, nil
			}
			// Release the read connection before publish queries the DB.
			rows.Close()
			if err := rows.Err(); err != nil {
				return packager.EPUBChapter{}, false, err
			}
			pc, ok, perr := prep.next()
			if !ok || perr != nil {
				return packager.EPUBChapter{}, ok, perr
			}
			addedRows = append(addedRows, cachedChapterRow{
				idx:             pc.idx,
				title:           pc.title,
				url:             pc.url,
				compressedXHTML: pc.compressedXHTML,
				rawLen:          len(pc.cleanXHTML),
				contentHash:     pc.contentHash,
			})
			return packager.EPUBChapter{Index: pc.idx, Title: pc.title, CleanXHTML: pc.cleanXHTML}, true, nil
		})
	})
	rows.Close()
	if err != nil {
		return IngestResult{}, err
	}
	defer pub.unlockBook()
	newHash, fullSHA, dstPath, fileSize, createdFile := pub.bookHash, pub.fullSHA, pub.dstPath, pub.fileSize, pub.created

	now := time.Now().UnixMilli()
	origName := sanitizeFileName(title) + ".epub"
	fnMD5Sum := md5.Sum([]byte(origName))
	fnMD5 := hex.EncodeToString(fnMD5Sum[:])

	// Step 2: Single SQLite transaction migrating active version and all user-facing references.
	newBookKey := blobstore.BookKey(newHash, newHash+".epub")
	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		if createdFile {
			s.deleteBlobBestEffort(newBookKey)
		}
		return IngestResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			if createdFile {
				s.deleteBlobBestEffort(newBookKey)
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

	if err := s.verifyExistingLibraryHashTx(ctx, tx, workID, newHash, fileSize, fullSHA); err != nil {
		return IngestResult{}, err
	}

	if err := insertCachedChapters(ctx, tx, workID, addedRows); err != nil {
		return IngestResult{}, err
	}

	if err := s.upsertSerialLibraryBookTx(ctx, tx, workID, newHash, origName, fnMD5, fileSize, fullSHA, now); err != nil {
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
	return s.RebuildAllChaptersWithProgress(ctx, workID, allChapters, replaceRules, sourceScope, nil)
}

// RebuildAllChaptersWithProgress is RebuildAllChapters with an optional per-chapter
// purification/packaging progress callback.
func (s *Service) RebuildAllChaptersWithProgress(ctx context.Context, workID string, allChapters []ChapterInput, replaceRules []legado.ReplaceRule, sourceScope string, onProgress func(done, total int)) (IngestResult, error) {
	if len(allChapters) == 0 {
		return IngestResult{}, errors.New("serial: at least one chapter is required for rebuild")
	}
	unlock := s.workLocks.lock(workID)
	defer unlock()

	var title, authorsJSON, desc, tagsJSON, coverFile, lang, publisher, published, isbn string
	if err := s.st.R.QueryRowContext(ctx, `
SELECT w.title, w.authors, w.description, w.tags, COALESCE(w.cover_file, ''),
       COALESCE(w.language, ''), COALESCE(w.publisher, ''), COALESCE(w.published, ''), COALESCE(w.isbn, '')
FROM works w
JOIN serial_sources ss ON ss.work_id = w.id
WHERE w.id = ?`, workID).Scan(&title, &authorsJSON, &desc, &tagsJSON, &coverFile, &lang, &publisher, &published, &isbn); err != nil {
		return IngestResult{}, fmt.Errorf("serial: load serial work %s: %w", workID, err)
	}
	var authors, tags []string
	_ = json.Unmarshal([]byte(authorsJSON), &authors)
	_ = json.Unmarshal([]byte(tagsJSON), &tags)
	author := strings.Join(authors, ", ")
	epubLang := strings.TrimSpace(lang)
	if epubLang == "" {
		epubLang = "zh-CN"
	}
	coverBytes, coverMIME, err := s.loadWorkCover(ctx, coverFile)
	if err != nil {
		return IngestResult{}, err
	}

	if err := validateChapterInputs(ctx, allChapters, 0, 0); err != nil {
		return IngestResult{}, err
	}
	identifier := StableIdentifier(workID)
	metaHash := ComputeMetaHash(title, author, identifier)
	titlePlan := legado.CompileReplacePlan(replaceRules, true, sourceScope)
	contentPlan := legado.CompileReplacePlan(replaceRules, false, sourceScope)
	buildRebuild := func(contentTag string) ([]cachedChapterRow, publishedLibraryFile, error) {
		rows := make([]cachedChapterRow, 0, len(allChapters))
		prep := newChapterBatchPreparer(ctx, allChapters, 0, titlePlan, contentPlan, true, onProgress)
		pub, berr := s.buildAndPublishLibraryFile(ctx, workID, "epub", func(w io.Writer) error {
			return packager.WriteReproducibleEPUBStream(ctx, w, packager.EPUBMeta{
				Identifier: identifier, Title: title, Author: author, Authors: authors,
				Description: desc, Language: epubLang, Publisher: publisher, Published: published, ISBN: isbn,
				Tags: tags, CoverBytes: coverBytes, CoverMIME: coverMIME,
				ChapterCount: len(allChapters), ContentTag: contentTag,
			}, func() (packager.EPUBChapter, bool, error) {
				pc, ok, perr := prep.next()
				if !ok || perr != nil {
					return packager.EPUBChapter{}, ok, perr
				}
				rows = append(rows, cachedChapterRow{
					idx:             pc.idx,
					title:           pc.title,
					url:             pc.url,
					compressedXHTML: pc.compressedXHTML,
					rawLen:          len(pc.cleanXHTML),
					contentHash:     pc.contentHash,
				})
				return packager.EPUBChapter{Index: pc.idx, Title: pc.title, CleanXHTML: pc.cleanXHTML}, true, nil
			})
		})
		return rows, pub, berr
	}
	rows, pub, err := buildRebuild("")
	if err != nil {
		var selfCol *selfPartialMD5CollisionError
		if errors.As(err, &selfCol) && len(selfCol.fullSHA) >= 16 {
			rows, pub, err = buildRebuild(selfCol.fullSHA[:16])
		}
		if err != nil {
			return IngestResult{}, err
		}
	}
	defer pub.unlockBook()
	newHash, fullSHA, dstPath, fileSize, createdFile := pub.bookHash, pub.fullSHA, pub.dstPath, pub.fileSize, pub.created
	now := time.Now().UnixMilli()
	origName := sanitizeFileName(title) + ".epub"
	fnMD5Sum := md5.Sum([]byte(origName))
	fnMD5 := hex.EncodeToString(fnMD5Sum[:])

	newBookKey := blobstore.BookKey(newHash, newHash+".epub")
	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		if createdFile {
			s.deleteBlobBestEffort(newBookKey)
		}
		return IngestResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			if createdFile {
				s.deleteBlobBestEffort(newBookKey)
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

	if err := s.verifyExistingLibraryHashTx(ctx, tx, workID, newHash, fileSize, fullSHA); err != nil {
		return IngestResult{}, err
	}

	if _, err = tx.ExecContext(ctx, `DELETE FROM serial_chapters WHERE work_id = ?`, workID); err != nil {
		return IngestResult{}, err
	}
	if err := insertCachedChapters(ctx, tx, workID, rows); err != nil {
		return IngestResult{}, err
	}

	if err := s.upsertSerialLibraryBookTx(ctx, tx, workID, newHash, origName, fnMD5, fileSize, fullSHA, now); err != nil {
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
	idx             int
	title           string
	url             string
	cleanXHTML      []byte
	compressedXHTML []byte
	rawLen          int
	contentHash     string
}

type preparedChapter struct {
	idx             int
	title           string
	url             string
	cleanText       string
	cleanXHTML      []byte
	compressedXHTML []byte
	contentHash     string
}

// chapterBatchPreparer purifies, formats, and pre-compresses chapters in bounded
// sliding parallel batches so multi-core CPUs accelerate heavy regex replace rules
// while preserving deterministic chapter order and F-20 bounded peak memory.
type chapterBatchPreparer struct {
	ctx         context.Context
	chapters    []ChapterInput
	baseIdx     int
	titlePlan   *legado.ReplacePlan
	contentPlan *legado.ReplacePlan
	isEPUB      bool
	onProgress  func(done, total int)
	workers     int
	batchSize   int

	cursor   int
	batch    []preparedChapter
	batchPos int
}

func newChapterBatchPreparer(
	ctx context.Context,
	chapters []ChapterInput,
	baseIdx int,
	titlePlan, contentPlan *legado.ReplacePlan,
	isEPUB bool,
	onProgress func(done, total int),
) *chapterBatchPreparer {
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers < 1 {
		workers = 1
	}
	batchSize := workers * 8
	if batchSize < 16 {
		batchSize = 16
	}
	return &chapterBatchPreparer{
		ctx:         ctx,
		chapters:    chapters,
		baseIdx:     baseIdx,
		titlePlan:   titlePlan,
		contentPlan: contentPlan,
		isEPUB:      isEPUB,
		onProgress:  onProgress,
		workers:     workers,
		batchSize:   batchSize,
	}
}

func (p *chapterBatchPreparer) prepareOne(offset int) preparedChapter {
	ch := p.chapters[offset]
	cleanTitle := p.titlePlan.ApplyContext(p.ctx, ch.Title)
	cleanText := p.contentPlan.ApplyContext(p.ctx, ch.Content)
	out := preparedChapter{
		idx:   p.baseIdx + offset,
		title: cleanTitle,
		url:   ch.URL,
	}
	if p.isEPUB {
		xhtml, sumHex := packager.BuildChapterXHTML(cleanTitle, cleanText)
		out.cleanXHTML = xhtml
		out.compressedXHTML = CompressChapterPayload(xhtml)
		out.contentHash = sumHex
	} else {
		out.cleanText = cleanText
	}
	return out
}

func (p *chapterBatchPreparer) fillBatch() error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	start := p.cursor
	end := start + p.batchSize
	if end > len(p.chapters) {
		end = len(p.chapters)
	}
	n := end - start
	p.cursor = end
	p.batchPos = 0

	if cap(p.batch) < n {
		p.batch = make([]preparedChapter, n)
	} else {
		p.batch = p.batch[:n]
	}

	// Inline fast path for tiny batches or single-core environments.
	if n < 4 || p.workers <= 1 {
		for j := 0; j < n; j++ {
			if err := p.ctx.Err(); err != nil {
				return err
			}
			p.batch[j] = p.prepareOne(start + j)
		}
		return p.ctx.Err()
	}

	workerCount := p.workers
	if workerCount > n {
		workerCount = n
	}
	var nextSlot atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workerCount)
	for range workerCount {
		go func() {
			defer wg.Done()
			for {
				if p.ctx.Err() != nil {
					return
				}
				j := int(nextSlot.Add(1) - 1)
				if j >= n {
					return
				}
				p.batch[j] = p.prepareOne(start + j)
			}
		}()
	}
	wg.Wait()
	return p.ctx.Err()
}

func (p *chapterBatchPreparer) next() (preparedChapter, bool, error) {
	if p.batchPos >= len(p.batch) {
		if p.cursor >= len(p.chapters) {
			p.batch = nil
			return preparedChapter{}, false, nil
		}
		if err := p.fillBatch(); err != nil {
			p.batch = nil
			return preparedChapter{}, false, err
		}
	}
	item := p.batch[p.batchPos]
	// Release uncompressed chapter bytes from the batch slice immediately so GC can reclaim them.
	p.batch[p.batchPos] = preparedChapter{}
	p.batchPos++
	if p.onProgress != nil {
		done := p.cursor - (len(p.batch) - p.batchPos)
		p.onProgress(done, len(p.chapters))
	}
	return item, true, nil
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

type selfPartialMD5CollisionError struct {
	fullSHA string
	err     error
}

func (e *selfPartialMD5CollisionError) Error() string { return e.err.Error() }
func (e *selfPartialMD5CollisionError) Unwrap() error { return e.err }

type publishedLibraryFile struct {
	bookHash     string
	fullSHA      string
	dstPath      string
	fileSize     int64
	created      bool
	lockedWorkID string
	unlockWork   func()
	unlockBook   func()
}

// buildAndPublishLibraryFile streams a packaged book to a temp file under the
// library tmp dir (hashing and size-capping as it writes, fsync before publish),
// then acquires the per-bookHash lock in canonical (workLocks -> bookLocks) order
// and publishes it to its content-addressed path without clobbering. On success,
// lock ownership is transferred to the caller via unlockWork/unlockBook so the
// lock stays held across DB commit and rollback cleanup. Peak memory is one
// chapter plus writer buffers, independent of book size (F-20).
func (s *Service) buildAndPublishLibraryFile(ctx context.Context, workID, ext string, build func(w io.Writer) error) (publishedLibraryFile, error) {
	tmpDir := s.tmpDir
	if tmpDir == "" {
		tmpDir = filepath.Join(filepath.Dir(s.libDir), "tmp")
	}
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return publishedLibraryFile{}, err
	}
	tmpPath := filepath.Join(tmpDir, ".serial-"+uuid.NewString())
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o640)
	if err != nil {
		return publishedLibraryFile{}, err
	}
	cleanupTmp := func() { _ = os.Remove(tmpPath) }
	defer cleanupTmp()

	h256 := sha256.New()
	buf := bufio.NewWriterSize(tmp, 64<<10)
	cw := &cappedHashWriter{w: buf, h: h256, limit: MaxSerialFileBytes}
	if err := build(cw); err != nil {
		_ = tmp.Close()
		return publishedLibraryFile{}, err
	}
	if err := buf.Flush(); err != nil {
		_ = tmp.Close()
		return publishedLibraryFile{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return publishedLibraryFile{}, err
	}
	fileSize := cw.size
	fullSHA := hex.EncodeToString(h256.Sum(nil))
	bookHash, err := hash.PartialMD5(tmp, fileSize)
	if err != nil {
		_ = tmp.Close()
		return publishedLibraryFile{}, err
	}
	if err := tmp.Close(); err != nil {
		return publishedLibraryFile{}, err
	}
	dstPath := s.libraryFilePath(bookHash, ext)

	var (
		lockedWorkID  string
		unlockWork    func()
		unlockBook    func()
		transferLocks bool
	)
	defer func() {
		if !transferLocks {
			if unlockBook != nil {
				unlockBook()
			}
			if unlockWork != nil {
				unlockWork()
			}
		}
	}()

	// Acquire workLocks (when needed) strictly BEFORE bookLocks to keep a deadlock-free DAG.
	if workID != "" {
		lockedWorkID = workID
		unlockBook = s.lockBookHash(bookHash)
	} else {
		for {
			var peekWorkID string
			_ = s.st.R.QueryRowContext(ctx, `SELECT work_id FROM library_books WHERE hash = ? LIMIT 1`, bookHash).Scan(&peekWorkID)
			if peekWorkID != "" {
				unlockWork = s.workLocks.lock(peekWorkID)
				lockedWorkID = peekWorkID
			}
			unlockBook = s.lockBookHash(bookHash)
			var curWorkID string
			qerr := s.st.R.QueryRowContext(ctx, `SELECT work_id FROM library_books WHERE hash = ? LIMIT 1`, bookHash).Scan(&curWorkID)
			if qerr == nil && curWorkID != lockedWorkID {
				unlockBook()
				unlockBook = nil
				if unlockWork != nil {
					unlockWork()
					unlockWork = nil
				}
				lockedWorkID = ""
				continue
			}
			break
		}
	}

	reusableWork := false
	existingVerifiedSHA := false
	if existing, qerr := s.st.Q.GetLibraryBook(ctx, bookHash); qerr == nil {
		if workID == "" {
			reusableWork = true
			if existing.FullSha256 != "" && existing.FullSha256 == fullSHA {
				existingVerifiedSHA = true
			}
		} else {
			if existing.WorkID != workID {
				return publishedLibraryFile{}, apperr.Conflict("file hash already belongs to another work")
			}
			if existing.Size != fileSize {
				return publishedLibraryFile{}, &selfPartialMD5CollisionError{
					fullSHA: fullSHA,
					err:     apperr.Conflict("partial MD5 collision: existing book has different file size"),
				}
			}
			if existing.FullSha256 != "" {
				if existing.FullSha256 != fullSHA {
					return publishedLibraryFile{}, &selfPartialMD5CollisionError{
						fullSHA: fullSHA,
						err:     apperr.Conflict("partial MD5 collision: existing book has different content"),
					}
				}
				existingVerifiedSHA = true
			}
		}
	} else if !store.IsNotFound(qerr) {
		return publishedLibraryFile{}, qerr
	}

	warmCache := func() {
		if !s.isRemoteStorage() && s.hotCache != nil && s.hotCache.Enabled() {
			s.hotCache.StoreFromLocalFile(bookHash, tmpPath, fileSize, strings.EqualFold(ext, "txt"))
		}
	}

	blobs := s.blobStore()
	bookKey := blobstore.BookKey(bookHash, bookHash+"."+strings.ToLower(ext))
	if localP, ok := blobs.LocalPath(bookKey); ok {
		dstPath = localP
		if fi, lerr := os.Stat(localP); lerr == nil && fi.IsDir() {
			return publishedLibraryFile{}, apperr.Conflict("library file path is a directory")
		}
	} else {
		dstPath = bookKey
	}

	if _, statErr := blobs.Stat(ctx, bookKey); statErr == nil {
		if !existingVerifiedSHA {
			diskSHA, herr := s.sha256Blob(ctx, bookKey)
			if herr != nil {
				return publishedLibraryFile{}, herr
			}
			if !reusableWork && diskSHA != fullSHA {
				return publishedLibraryFile{}, apperr.Conflict("partial MD5 collision: existing file in storage has different content")
			}
			fullSHA = diskSHA
		}
		warmCache()
		transferLocks = true
		return publishedLibraryFile{
			bookHash: bookHash, fullSHA: fullSHA, dstPath: dstPath, fileSize: fileSize,
			created: false, lockedWorkID: lockedWorkID, unlockWork: unlockWork, unlockBook: unlockBook,
		}, nil
	} else if !errors.Is(statErr, blobstore.ErrNotExist) && !errors.Is(statErr, os.ErrNotExist) {
		return publishedLibraryFile{}, statErr
	}

	contentType := library.Format(strings.ToUpper(ext)).MIME()
	published, err := blobs.PutFromFile(ctx, bookKey, tmpPath, blobstore.PutOptions{
		ContentType: contentType,
		NoClobber:   true,
	})
	if err != nil {
		// Because bookLocks serializes concurrent publishes on bookHash, no in-flight peer
		// holds an uncommitted upload for this key; delete bookKey when no committed row owns it.
		if !reusableWork && !errors.Is(err, blobstore.ErrAlreadyExists) {
			checkCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, qerr := s.st.Q.GetLibraryBook(checkCtx, bookHash)
			cancel()
			if store.IsNotFound(qerr) {
				s.deleteBlobBestEffort(bookKey)
			}
		}
		return publishedLibraryFile{}, err
	}
	if !published {
		if !existingVerifiedSHA {
			diskSHA, herr := s.sha256Blob(ctx, bookKey)
			if herr != nil {
				return publishedLibraryFile{}, herr
			}
			if !reusableWork && diskSHA != fullSHA {
				return publishedLibraryFile{}, apperr.Conflict("partial MD5 collision: existing file in storage has different content")
			}
			fullSHA = diskSHA
		}
	}
	warmCache()
	transferLocks = true
	return publishedLibraryFile{
		bookHash: bookHash, fullSHA: fullSHA, dstPath: dstPath, fileSize: fileSize,
		created: published, lockedWorkID: lockedWorkID, unlockWork: unlockWork, unlockBook: unlockBook,
	}, nil
}

// prepareCoverFile persists an optional cover image using the same work-sharded, content-addressed
// layout as library.Service so CoverFile lookups/ETags stay consistent across both ingests.
func (s *Service) prepareCoverFile(workID string, data []byte, mime string) (coverFile, coverHash string, created bool, err error) {
	return s.prepareCoverFileCtx(context.Background(), workID, data, mime)
}

func (s *Service) prepareCoverFileCtx(ctx context.Context, workID string, data []byte, mime string) (coverFile, coverHash string, created bool, err error) {
	if len(data) == 0 {
		return "", "", false, nil
	}
	sum := sha256.Sum256(data)
	coverHash = hex.EncodeToString(sum[:8])
	ext := coverFileExt(mime, data)
	workHex := strings.TrimPrefix(workID, "wk_")
	coverFile = workHex + "-" + coverHash + "." + ext
	coverKey := blobstore.CoverKey(coverFile)
	blobs := s.blobStore()
	if _, statErr := blobs.Stat(ctx, coverKey); statErr == nil {
		return coverFile, coverHash, false, nil
	} else if !errors.Is(statErr, blobstore.ErrNotExist) && !errors.Is(statErr, os.ErrNotExist) {
		return "", "", false, statErr
	}
	if err := blobs.Put(ctx, coverKey, bytes.NewReader(data), int64(len(data)), blobstore.PutOptions{
		ContentType: library.CoverMIME(coverFile),
		NoClobber:   true,
	}); err != nil {
		if errors.Is(err, blobstore.ErrAlreadyExists) {
			return coverFile, coverHash, false, nil
		}
		return "", "", false, err
	}
	return coverFile, coverHash, true, nil
}

// loadWorkCover reads the existing work cover image so incremental serial
// rebuilds keep the cover embedded in the EPUB. Only empty coverFile,
// missing blobs (ErrNotExist), or oversized/empty data degrade to no cover;
// transient S3 or I/O failures abort the rebuild so a coverless EPUB is never committed.
func (s *Service) loadWorkCover(ctx context.Context, coverFile string) ([]byte, string, error) {
	if coverFile == "" {
		return nil, "", nil
	}
	blobs := s.blobStore()
	rc, _, err := blobs.Open(ctx, blobstore.CoverKey(coverFile))
	if err != nil {
		if errors.Is(err, blobstore.ErrNotExist) || errors.Is(err, os.ErrNotExist) {
			return nil, "", nil
		}
		return nil, "", fmt.Errorf("serial: load cover %q: %w", coverFile, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, packager.MaxCoverBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("serial: read cover %q: %w", coverFile, err)
	}
	if len(data) == 0 || len(data) > packager.MaxCoverBytes {
		return nil, "", nil
	}
	return data, library.CoverMIME(coverFile), nil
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
// Service methods pre-verify fullSHA against storage in buildAndPublishLibraryFile BEFORE opening
// the write transaction, so verifyExistingLibraryHashTx never performs network/blob I/O inside tx.
func verifyExistingLibraryHashTx(ctx context.Context, tx *sql.Tx, workID, hash string, size int64, fullSHA, diskPath string) error {
	return verifyExistingLibraryHashTxWithLookup(ctx, tx, workID, hash, size, fullSHA, func(ctx context.Context) (string, bool, error) {
		if diskPath == "" {
			return "", false, nil
		}
		if _, statErr := os.Stat(diskPath); statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, statErr
		}
		sum, err := fileSHA256(diskPath)
		return sum, err == nil, err
	})
}

func (s *Service) verifyExistingLibraryHashTx(ctx context.Context, tx *sql.Tx, workID, hash string, size int64, fullSHA string) error {
	return verifyExistingLibraryHashTxWithLookup(ctx, tx, workID, hash, size, fullSHA, func(context.Context) (string, bool, error) {
		// buildAndPublishLibraryFile already verified fullSHA against the stored blob outside
		// this write transaction; backfill legacy empty full_sha256 directly without network I/O.
		return fullSHA, fullSHA != "", nil
	})
}

func verifyExistingLibraryHashTxWithLookup(ctx context.Context, tx *sql.Tx, workID, hash string, size int64, fullSHA string, lookupSHA func(context.Context) (string, bool, error)) error {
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
		diskSHA, found, herr := lookupSHA(ctx)
		if herr != nil {
			return herr
		}
		if found {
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

func (s *Service) upsertSerialLibraryBookTx(ctx context.Context, tx *sql.Tx, workID, hash, origName, fnMD5 string, size int64, fullSHA string, now int64) error {
	if err := s.verifyExistingLibraryHashTx(ctx, tx, workID, hash, size, fullSHA); err != nil {
		return err
	}
	return execUpsertSerialLibraryBookTx(ctx, tx, workID, hash, origName, fnMD5, size, fullSHA, now)
}

func upsertSerialLibraryBookTx(ctx context.Context, tx *sql.Tx, workID, hash, origName, fnMD5 string, size int64, fullSHA, dstPath string, now int64) error {
	if err := verifyExistingLibraryHashTx(ctx, tx, workID, hash, size, fullSHA, dstPath); err != nil {
		return err
	}
	return execUpsertSerialLibraryBookTx(ctx, tx, workID, hash, origName, fnMD5, size, fullSHA, now)
}

func execUpsertSerialLibraryBookTx(ctx context.Context, tx *sql.Tx, workID, hash, origName, fnMD5 string, size int64, fullSHA string, now int64) error {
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
	// On PK conflict (e.g. v1 -> v2 -> v1), merge fields by LWW clock (and always prefer the active
	// migrated revision when the target row at newHash is tombstoned).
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
  created_at, COALESCE(updated_at, ?), NULL, uploaded_at, ?
FROM books WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash) DO UPDATE SET
  meta_hash = excluded.meta_hash,
  format = excluded.format,
  title = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.metadata_updated_at, excluded.updated_at, 0) >= COALESCE(books.metadata_updated_at, books.updated_at, 0) THEN excluded.title ELSE books.title END,
  source_title = COALESCE(excluded.source_title, books.source_title),
  original_filename = COALESCE(excluded.original_filename, books.original_filename),
  author = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.metadata_updated_at, excluded.updated_at, 0) >= COALESCE(books.metadata_updated_at, books.updated_at, 0) THEN excluded.author ELSE books.author END,
  group_id = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.group_updated_at, 0) >= COALESCE(books.group_updated_at, 0) THEN excluded.group_id ELSE books.group_id END,
  group_name = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.group_updated_at, 0) >= COALESCE(books.group_updated_at, 0) THEN excluded.group_name ELSE books.group_name END,
  group_updated_at = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.group_updated_at, 0) >= COALESCE(books.group_updated_at, 0) THEN excluded.group_updated_at ELSE books.group_updated_at END,
  tags = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.metadata_updated_at, excluded.updated_at, 0) >= COALESCE(books.metadata_updated_at, books.updated_at, 0) THEN excluded.tags ELSE books.tags END,
  progress = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(books.updated_at, 0) THEN excluded.progress ELSE books.progress END,
  reading_status = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.reading_status_updated_at, 0) >= COALESCE(books.reading_status_updated_at, 0) THEN excluded.reading_status ELSE books.reading_status END,
  reading_status_updated_at = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.reading_status_updated_at, 0) >= COALESCE(books.reading_status_updated_at, 0) THEN excluded.reading_status_updated_at ELSE books.reading_status_updated_at END,
  cover_hash = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.cover_updated_at, 0) >= COALESCE(books.cover_updated_at, 0) THEN excluded.cover_hash ELSE books.cover_hash END,
  cover_updated_at = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.cover_updated_at, 0) >= COALESCE(books.cover_updated_at, 0) THEN excluded.cover_updated_at ELSE books.cover_updated_at END,
  page_count = COALESCE(excluded.page_count, books.page_count),
  metadata = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.metadata_updated_at, excluded.updated_at, 0) >= COALESCE(books.metadata_updated_at, books.updated_at, 0) THEN COALESCE(excluded.metadata, books.metadata) ELSE books.metadata END,
  metadata_updated_at = CASE WHEN books.deleted_at IS NOT NULL OR COALESCE(excluded.metadata_updated_at, excluded.updated_at, 0) >= COALESCE(books.metadata_updated_at, books.updated_at, 0) THEN excluded.metadata_updated_at ELSE books.metadata_updated_at END,
  uploaded_at = COALESCE(excluded.uploaded_at, books.uploaded_at),
  updated_at = MAX(COALESCE(books.updated_at, 0), COALESCE(excluded.updated_at, 0), ?),
  deleted_at = NULL,
  synced_at = MAX(excluded.synced_at, books.synced_at + 1)`,
		newHash, metaHash, now, now, oldHash, now); err != nil {
		return fmt.Errorf("serial: migrate books: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE books SET updated_at = MAX(COALESCE(updated_at, 0), ?), synced_at = MAX(?, synced_at + 1) WHERE book_hash = ? AND deleted_at IS NULL`,
		now, now, newHash); err != nil {
		return fmt.Errorf("serial: bump migrated books clock: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE books SET deleted_at = ?, updated_at = ?, synced_at = MAX(?, synced_at + 1), meta_hash = ? WHERE book_hash = ? AND deleted_at IS NULL`,
		now, now, now, metaHash, oldHash); err != nil {
		return fmt.Errorf("serial: tombstone old books: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE books SET meta_hash = ? WHERE book_hash IN (?, ?)`, metaHash, oldHash, newHash); err != nil {
		return fmt.Errorf("serial: update books meta_hash: %w", err)
	}

	// Migrate book_configs (reading progress / location / xpointer / view_settings / tts_packs) -> new_hash.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO book_configs (
  user_id, book_hash, meta_hash, location, xpointer, progress, rsvp_position,
  search_config, view_settings, tts_packs, created_at, updated_at, deleted_at
)
SELECT
  user_id, ?, ?, location, xpointer, progress, rsvp_position,
  search_config, view_settings, tts_packs, created_at, COALESCE(updated_at, ?), NULL
FROM book_configs WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash) DO UPDATE SET
  meta_hash = excluded.meta_hash,
  location = CASE WHEN book_configs.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_configs.updated_at, 0) THEN excluded.location ELSE book_configs.location END,
  xpointer = CASE WHEN book_configs.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_configs.updated_at, 0) THEN excluded.xpointer ELSE book_configs.xpointer END,
  progress = CASE WHEN book_configs.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_configs.updated_at, 0) THEN excluded.progress ELSE book_configs.progress END,
  rsvp_position = CASE WHEN book_configs.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_configs.updated_at, 0) THEN COALESCE(excluded.rsvp_position, book_configs.rsvp_position) ELSE book_configs.rsvp_position END,
  search_config = CASE WHEN book_configs.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_configs.updated_at, 0) THEN COALESCE(excluded.search_config, book_configs.search_config) ELSE book_configs.search_config END,
  view_settings = CASE WHEN book_configs.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_configs.updated_at, 0) THEN COALESCE(excluded.view_settings, book_configs.view_settings) ELSE book_configs.view_settings END,
  tts_packs = CASE WHEN book_configs.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_configs.updated_at, 0) THEN COALESCE(excluded.tts_packs, book_configs.tts_packs) ELSE book_configs.tts_packs END,
  updated_at = MAX(COALESCE(book_configs.updated_at, 0), COALESCE(excluded.updated_at, 0), ?),
  deleted_at = NULL`,
		newHash, metaHash, now, oldHash, now); err != nil {
		return fmt.Errorf("serial: migrate book_configs: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE book_configs SET updated_at = MAX(COALESCE(updated_at, 0), ?) WHERE book_hash = ? AND deleted_at IS NULL`, now, newHash); err != nil {
		return fmt.Errorf("serial: bump migrated book_configs clock: %w", err)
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
  text, style, color, note, global, ink, crosspoint, created_at, COALESCE(updated_at, ?), NULL
FROM book_notes WHERE book_hash = ? AND deleted_at IS NULL
ON CONFLICT(user_id, book_hash, id) DO UPDATE SET
  meta_hash = excluded.meta_hash,
  type = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN excluded.type ELSE book_notes.type END,
  cfi = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN excluded.cfi ELSE book_notes.cfi END,
  xpointer0 = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN excluded.xpointer0 ELSE book_notes.xpointer0 END,
  xpointer1 = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN excluded.xpointer1 ELSE book_notes.xpointer1 END,
  page = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN excluded.page ELSE book_notes.page END,
  text = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN excluded.text ELSE book_notes.text END,
  style = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN excluded.style ELSE book_notes.style END,
  color = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN excluded.color ELSE book_notes.color END,
  note = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN excluded.note ELSE book_notes.note END,
  global = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN COALESCE(excluded.global, book_notes.global) ELSE book_notes.global END,
  ink = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN COALESCE(excluded.ink, book_notes.ink) ELSE book_notes.ink END,
  crosspoint = CASE WHEN book_notes.deleted_at IS NOT NULL OR COALESCE(excluded.updated_at, 0) >= COALESCE(book_notes.updated_at, 0) THEN COALESCE(excluded.crosspoint, book_notes.crosspoint) ELSE book_notes.crosspoint END,
  updated_at = MAX(COALESCE(book_notes.updated_at, 0), COALESCE(excluded.updated_at, 0), ?),
  deleted_at = NULL`,
		newHash, metaHash, now, oldHash, now); err != nil {
		return fmt.Errorf("serial: migrate book_notes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE book_notes SET updated_at = MAX(COALESCE(updated_at, 0), ?) WHERE book_hash = ? AND deleted_at IS NULL`, now, newHash); err != nil {
		return fmt.Errorf("serial: bump migrated book_notes clock: %w", err)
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
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	r := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "*", "_", "?", "_", `"`, "_", "<", "_", ">", "_", "|", "_")
	out := strings.TrimSpace(r.Replace(cleaned))
	out = strings.Trim(out, ".")
	if len(out) > maxSanitizedNameBytes {
		end := maxSanitizedNameBytes
		for end > 0 && !utf8.RuneStart(out[end]) {
			end--
		}
		out = strings.TrimSpace(out[:end])
		out = strings.Trim(out, ".")
	}
	if out == "" {
		return "book"
	}
	return out
}
