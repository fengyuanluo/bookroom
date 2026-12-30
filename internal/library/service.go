// Package library owns the shared book collection: multi-format works, physical book files, covers,
// conservative auto-grouping, and per-user shelf/status/progress state materialized into Readest `books`
// rows on demand (ADR 0014, ADR 0018).
package library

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
	"hash/fnv"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"bookroom/internal/apperr"
	"bookroom/internal/blobstore"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// Service is the library. Local metadata/tmp/thumb/cache paths live under DataDir;
// books and covers are persisted via blobs (local filesystem or S3).
type Service struct {
	st         *store.Store
	blobs      blobstore.Store
	dataDir    string
	libDir     string
	coverDir   string
	thumbDir   string
	tmpDir     string
	maxUpload  int64
	autoScrape bool

	hotCache *HotCache
	thumbs   thumbCache
	locks    [1024]sync.Mutex // hash-sharded locks serializing concurrent storage operations on the same hash
	cache    libCache

	// OnScrapeQueued is called after an ingest queued a scrape job (the scraper's wake-up).
	OnScrapeQueued func()
}

// New prepares a local-filesystem-backed library under dataDir.
func New(st *store.Store, dataDir string, maxUpload int64, autoScrape bool) (*Service, error) {
	blobs, err := blobstore.NewLocal(dataDir)
	if err != nil {
		return nil, err
	}
	return NewWithBlobStore(st, dataDir, maxUpload, autoScrape, blobs)
}

// NewWithBlobStore prepares the library backed by blobs (local or S3) while keeping
// upload spools, thumbnail cache, and HotCache under local dataDir.
func NewWithBlobStore(st *store.Store, dataDir string, maxUpload int64, autoScrape bool, blobs blobstore.Store) (*Service, error) {
	if blobs == nil {
		var err error
		blobs, err = blobstore.NewLocal(dataDir)
		if err != nil {
			return nil, err
		}
	}
	s := &Service{
		st: st, blobs: blobs, dataDir: dataDir,
		libDir:    filepath.Join(dataDir, "library"),
		coverDir:  filepath.Join(dataDir, "covers"),
		thumbDir:  filepath.Join(dataDir, "thumbs"),
		tmpDir:    filepath.Join(dataDir, "tmp"),
		maxUpload: maxUpload, autoScrape: autoScrape,
	}
	dirs := []string{s.tmpDir, s.thumbDir}
	if blobs.Backend() == blobstore.BackendLocal {
		dirs = append(dirs, s.libDir, s.coverDir)
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	hc, err := NewHotCache(filepath.Join(dataDir, "cache", "books"), DefaultHotCacheMaxBytes)
	if err != nil {
		return nil, err
	}
	s.hotCache = hc
	return s, nil
}

// BlobStore returns the underlying object storage backend.
func (s *Service) BlobStore() blobstore.Store { return s.blobs }

// IsRemoteStorage reports whether books/covers are stored in remote object storage (S3).
func (s *Service) IsRemoteStorage() bool {
	return s != nil && s.blobs != nil && s.blobs.Backend() == blobstore.BackendS3
}

// ThumbDir is the local SSD directory caching resized cover thumbnails.
func (s *Service) ThumbDir() string { return s.thumbDir }

// ConfigureHotCache sets the local SSD hot cache byte budget (0 disables caching).
func (s *Service) ConfigureHotCache(maxBytes int64) error {
	hc, err := NewHotCache(filepath.Join(s.dataDir, "cache", "books"), maxBytes)
	if err != nil {
		return err
	}
	s.hotCache = hc
	return nil
}

// HotCache returns the service's local SSD book hot cache.
func (s *Service) HotCache() *HotCache { return s.hotCache }

// TmpDir is where streamed uploads are spooled before they are hashed.
func (s *Service) TmpDir() string { return s.tmpDir }

// MaxUpload is the configured maximum upload size in bytes.
func (s *Service) MaxUpload() int64 { return s.maxUpload }

// AutoScrape reports whether background metadata scraping is enabled.
func (s *Service) AutoScrape() bool { return s.autoScrape }

var errRetryLock = errors.New("library: retry lock")

func (s *Service) lockIndex(key string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return h.Sum32() % uint32(len(s.locks))
}

func (s *Service) lock(key string) func() {
	mu := &s.locks[s.lockIndex(key)]
	mu.Lock()
	return mu.Unlock
}

// lockMany acquires the hash-sharded mutexes for all non-empty keys in canonical ascending shard-index
// order (deduplicating colliding shards) so multi-entity operations (DeleteWork, MergeWorks, MoveFile,
// and work-scoped cover mutations) never deadlock or race on disk cleanup.
func (s *Service) lockMany(keys ...string) func() {
	idxs := make([]uint32, 0, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		idxs = append(idxs, s.lockIndex(k))
	}
	if len(idxs) == 0 {
		return func() {}
	}
	slices.Sort(idxs)
	idxs = slices.Compact(idxs)
	for _, idx := range idxs {
		s.locks[idx].Lock()
	}
	return func() {
		for i := len(idxs) - 1; i >= 0; i-- {
			s.locks[idxs[i]].Unlock()
		}
	}
}

// IngestOptions tunes one ingest.
type IngestOptions struct {
	AddedBy    string // user id of the uploader; "" for server-side imports
	Shelf      string // shelf to put the book on for AddedBy
	ExpectHash string // when set, the file must hash to this value (Readest storage uploads)
	// WorkID explicitly attaches a newly ingested file to an existing work (admin-only).
	// Returns 404 when WorkID does not exist, and 409 when the file hash already belongs to another work.
	WorkID string
	// SkipProjection names a user whose Readest client pushes its own books row for this file, so the server
	// must not race it with a projected row.
	SkipProjection string
	// SeedMetadata provides external metadata (e.g. from a search source). On a newly created work,
	// non-empty fields take precedence over embedded/filename parsing; on an existing work, only empty
	// unlocked fields are filled.
	SeedMetadata *Metadata
	SeedSource   string
	// SeedCover and SeedCoverExt provide an external cover image used when the file has no embedded cover
	// (or when filling an existing coverless work if cover is unlocked).
	SeedCover    []byte
	SeedCoverExt string
	// DeferScrapeWake skips waking the scrape worker at the end of ingest so callers attaching an
	// external cover can call WakeScrape afterwards.
	DeferScrapeWake bool
}

// WakeScrape notifies the background scrape worker when auto-scraping is enabled.
func (s *Service) WakeScrape() {
	if s.autoScrape && s.OnScrapeQueued != nil {
		s.OnScrapeQueued()
	}
}

// IngestReader spools r to disk and ingests it. created is false when the hash was already in the library.
func (s *Service) IngestReader(ctx context.Context, r io.Reader, name string, opts IngestOptions) (model.Book, bool, error) {
	if _, ok := FormatOf(name); !ok {
		return model.Book{}, false, apperr.Unsupported("unsupported file type: " + filepath.Ext(name))
	}
	tmp, sum, _, err := s.spoolDigest(r)
	if err != nil {
		return model.Book{}, false, err
	}
	defer os.Remove(tmp) // no-op after a successful rename into the library
	b, created, _, err := s.ingestWithDigest(ctx, tmp, true, name, sum, opts)
	return b, created, err
}

// IngestSpooledFile ingests an already-spooled temporary file (taking ownership and deleting it if unused).
func (s *Service) IngestSpooledFile(ctx context.Context, tmpPath, name string, opts IngestOptions) (model.Book, bool, error) {
	return s.IngestSpooledFileWithDigest(ctx, tmpPath, name, "", opts)
}

// IngestSpooledFileWithDigest ingests a spooled temporary file whose full SHA-256 digest was already computed during spooling.
func (s *Service) IngestSpooledFileWithDigest(ctx context.Context, tmpPath, name, shaHex string, opts IngestOptions) (model.Book, bool, error) {
	defer os.Remove(tmpPath)
	if _, ok := FormatOf(name); !ok {
		return model.Book{}, false, apperr.Unsupported("unsupported file type: " + filepath.Ext(name))
	}
	b, created, _, err := s.ingestWithDigest(ctx, tmpPath, true, name, shaHex, opts)
	return b, created, err
}

// Spool copies r into a temporary file, enforcing the upload limit. F-35: it does
// not compute a SHA-256 that callers discard (IngestSpooledFile hashes the file).
func (s *Service) Spool(r io.Reader) (string, error) {
	f, err := os.CreateTemp(s.tmpDir, "upload-*")
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, io.LimitReader(r, s.maxUpload+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > s.maxUpload {
		err = apperr.TooLarge(fmt.Sprintf("file exceeds %d bytes", s.maxUpload))
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// SpoolWithDigest copies r into a temporary file while computing its SHA-256 digest and byte size.
func (s *Service) SpoolWithDigest(r io.Reader) (string, string, int64, error) {
	return s.spoolDigest(r)
}

func (s *Service) spoolDigest(r io.Reader) (string, string, int64, error) {
	f, err := os.CreateTemp(s.tmpDir, "upload-*")
	if err != nil {
		return "", "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, s.maxUpload+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > s.maxUpload {
		err = apperr.TooLarge(fmt.Sprintf("file exceeds %d bytes", s.maxUpload))
	}
	if err != nil {
		os.Remove(f.Name())
		return "", "", 0, err
	}
	return f.Name(), hex.EncodeToString(h.Sum(nil)), n, nil
}

// IngestFile imports a file that stays where it is: it is hard-linked into the library when possible and
// copied otherwise.
func (s *Service) IngestFile(ctx context.Context, path string, opts IngestOptions) (model.Book, bool, error) {
	b, created, _, err := s.IngestFileDetailed(ctx, path, opts)
	return b, created, err
}

// IngestFileDetailed imports path like IngestFile and additionally reports whether a brand-new work was created
// (as opposed to attaching the new file to an existing work).
func (s *Service) IngestFileDetailed(ctx context.Context, path string, opts IngestOptions) (book model.Book, createdFile bool, createdWork bool, err error) {
	if _, ok := FormatOf(path); !ok {
		return model.Book{}, false, false, apperr.Unsupported("unsupported file type: " + filepath.Ext(path))
	}
	return s.ingestWithDigest(ctx, path, false, filepath.Base(path), "", opts)
}

func (s *Service) ingestWithDigest(ctx context.Context, src string, owned bool, name, incomingSHA256 string, opts IngestOptions) (model.Book, bool, bool, error) {
	if opts.WorkID != "" && !IsWorkID(opts.WorkID) {
		return model.Book{}, false, false, apperr.BadRequest("invalid workId")
	}
	format, ok := FormatOf(name)
	if !ok {
		return model.Book{}, false, false, apperr.Unsupported("unsupported file type: " + filepath.Ext(name))
	}
	if opts.WorkID != "" {
		hasW, err := s.HasWork(ctx, opts.WorkID)
		if err != nil {
			return model.Book{}, false, false, err
		}
		if !hasW {
			return model.Book{}, false, false, apperr.NotFound("no such work")
		}
	}

	hash, size, err := PartialMD5File(src)
	if err != nil {
		return model.Book{}, false, false, err
	}
	if size == 0 {
		return model.Book{}, false, false, apperr.BadRequest("empty file")
	}
	if opts.ExpectHash != "" && opts.ExpectHash != hash {
		return model.Book{}, false, false, apperr.BadRequest("file content does not match bookHash")
	}
	if incomingSHA256 == "" {
		incomingSHA256, err = sha256File(src)
		if err != nil {
			return model.Book{}, false, false, err
		}
	}
	if existingRow, err := s.st.Q.GetLibraryBookWithWork(ctx, hash); err == nil {
		if opts.WorkID != "" && existingRow.LibraryBook.WorkID != opts.WorkID {
			return model.Book{}, false, false, apperr.Conflict("file already belongs to another work")
		}
		return s.completeExistingIngest(ctx, hash, size, incomingSHA256, opts)
	} else if !store.IsNotFound(err) {
		return model.Book{}, false, false, err
	}

	m, err := ValidateAndParse(ctx, src, format, name)
	if err != nil {
		return model.Book{}, false, false, err
	}
	now := time.Now().UnixMilli()
	lb := db.LibraryBook{
		Hash:             hash,
		Format:           string(format),
		Size:             size,
		FileName:         hash + "." + format.Ext(),
		OriginalFilename: name,
		FilenameMd5:      md5Hex(name),
		FullSha256:       incomingSHA256,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if m.PageCount != nil {
		lb.PageCount = new(int64(*m.PageCount))
	}
	if opts.AddedBy != "" {
		lb.AddedBy = new(opts.AddedBy)
	}

	// Build candidate metadata for work creation / empty-unlocked-field fill.
	candWork := db.Work{
		Title:        m.Title,
		Authors:      encodeList(m.Authors),
		Series:       m.Series,
		SeriesIndex:  m.SeriesIndex,
		Description:  m.Description,
		Publisher:    m.Publisher,
		Published:    m.Published,
		Language:     m.Language,
		Isbn:         m.ISBN,
		Tags:         encodeList(m.Tags),
		WorkType:     string(model.WorkTypeUnknown),
		LockedFields: "[]",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	fieldSources := map[string]string{}
	recordEmbedded := func(field model.MetadataField, present bool) {
		if present {
			fieldSources[string(field)] = "embedded"
		}
	}
	recordEmbedded(model.MetadataFieldTitle, strings.TrimSpace(m.Title) != "")
	recordEmbedded(model.MetadataFieldAuthors, len(m.Authors) > 0)
	recordEmbedded(model.MetadataFieldSeries, strings.TrimSpace(m.Series) != "")
	recordEmbedded(model.MetadataFieldSeriesIndex, m.SeriesIndex != nil)
	recordEmbedded(model.MetadataFieldDescription, strings.TrimSpace(m.Description) != "")
	recordEmbedded(model.MetadataFieldPublisher, strings.TrimSpace(m.Publisher) != "")
	recordEmbedded(model.MetadataFieldPublished, strings.TrimSpace(m.Published) != "")
	recordEmbedded(model.MetadataFieldLanguage, strings.TrimSpace(m.Language) != "")
	recordEmbedded(model.MetadataFieldIsbn, strings.TrimSpace(m.ISBN) != "")
	recordEmbedded(model.MetadataFieldTags, len(m.Tags) > 0)
	if len(m.Cover) > 0 && m.CoverExt != "" {
		fieldSources[string(model.MetadataFieldCover)] = "embedded"
	}
	applySeedToNewWork(&candWork, opts.SeedMetadata)
	seedSrc := strings.TrimSpace(opts.SeedSource)
	if seedSrc == "" && (opts.SeedMetadata != nil || len(opts.SeedCover) > 0) {
		seedSrc = "discover"
	}
	if opts.SeedMetadata != nil && seedSrc != "" {
		if strings.TrimSpace(opts.SeedMetadata.Title) != "" {
			fieldSources[string(model.MetadataFieldTitle)] = seedSrc
		}
		if len(cleanList(opts.SeedMetadata.Authors)) > 0 {
			fieldSources[string(model.MetadataFieldAuthors)] = seedSrc
		}
		if strings.TrimSpace(opts.SeedMetadata.Series) != "" {
			fieldSources[string(model.MetadataFieldSeries)] = seedSrc
		}
		if opts.SeedMetadata.SeriesIndex != nil {
			fieldSources[string(model.MetadataFieldSeriesIndex)] = seedSrc
		}
		if strings.TrimSpace(opts.SeedMetadata.Description) != "" {
			fieldSources[string(model.MetadataFieldDescription)] = seedSrc
		}
		if strings.TrimSpace(opts.SeedMetadata.Publisher) != "" {
			fieldSources[string(model.MetadataFieldPublisher)] = seedSrc
		}
		if strings.TrimSpace(opts.SeedMetadata.Published) != "" {
			fieldSources[string(model.MetadataFieldPublished)] = seedSrc
		}
		if strings.TrimSpace(opts.SeedMetadata.Language) != "" {
			fieldSources[string(model.MetadataFieldLanguage)] = seedSrc
		}
		if _, ok := NormalizeISBN(opts.SeedMetadata.ISBN); ok {
			fieldSources[string(model.MetadataFieldIsbn)] = seedSrc
		}
		if len(cleanList(opts.SeedMetadata.Tags)) > 0 {
			fieldSources[string(model.MetadataFieldTags)] = seedSrc
		}
		if opts.SeedMetadata.WorkType != "" && opts.SeedMetadata.WorkType != model.WorkTypeUnknown {
			fieldSources[string(model.MetadataFieldWorkType)] = seedSrc
		}
	}
	if len(m.Cover) == 0 && len(opts.SeedCover) > 0 && opts.SeedCoverExt != "" && seedSrc != "" {
		fieldSources[string(model.MetadataFieldCover)] = seedSrc
	}
	if candWork.Title == "" {
		candWork.Title = strings.TrimSuffix(name, filepath.Ext(name))
		fieldSources[string(model.MetadataFieldTitle)] = "filename"
	}
	if candWork.Isbn != "" && (candWork.WorkType == "" || candWork.WorkType == string(model.WorkTypeUnknown)) {
		candWork.WorkType = string(model.WorkTypePublished)
	}
	if seedSrc != "" {
		candWork.MetadataSource = seedSrc
	} else if len(fieldSources) > 0 && candWork.MetadataSource == "" {
		candWork.MetadataSource = "embedded"
	}
	candWork.FieldSources = EncodeFieldSources(fieldSources)
	refreshWorkNorms(&candWork)

	coverData, coverExt := m.Cover, m.CoverExt
	if len(coverData) == 0 || coverExt == "" {
		coverData, coverExt = opts.SeedCover, opts.SeedCoverExt
	}

	newWorkID, err := NewWorkID()
	if err != nil {
		return model.Book{}, false, false, err
	}
	precollectIDs, err := s.precollectAutoGroupWorkIDs(ctx, &candWork)
	if err != nil {
		return model.Book{}, false, false, err
	}
	lockKeys := []string{hash, newWorkID, opts.WorkID}
	lockKeys = append(lockKeys, precollectIDs...)
	lockedWorkIDs := make(map[string]bool, len(lockKeys))
	for _, k := range lockKeys {
		if IsWorkID(k) {
			lockedWorkIDs[k] = true
		}
	}

	unlock := s.lockMany(lockKeys...)
	unlocked := false
	releaseLocks := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer releaseLocks()

	// Re-check under the hash lock BEFORE touching disk so concurrent in-process uploads of the same hash
	// never overwrite or delete an already-committed physical file.
	if existingLB, err := s.st.WQ.GetLibraryBook(ctx, hash); err == nil {
		releaseLocks()
		if opts.WorkID != "" && existingLB.WorkID != opts.WorkID {
			return model.Book{}, false, false, apperr.Conflict("file already belongs to another work")
		}
		return s.completeExistingIngest(ctx, hash, size, incomingSHA256, opts)
	} else if !store.IsNotFound(err) {
		return model.Book{}, false, false, err
	}

	bookKey := blobstore.BookKey(lb.Hash, lb.FileName)
	dest := s.bookPath(&lb)
	placedNewFile := false
	if _, statErr := s.blobs.Stat(ctx, bookKey); statErr == nil {
		existingSHA, herr := s.sha256Blob(ctx, bookKey)
		if herr != nil {
			return model.Book{}, false, false, herr
		}
		if existingSHA != incomingSHA256 {
			return model.Book{}, false, false, apperr.Conflict("partial MD5 collision: existing file in storage has different content")
		}
		// Reuse the identical pre-existing file; never overwrite or delete it.
	} else if errors.Is(statErr, blobstore.ErrNotExist) || errors.Is(statErr, os.ErrNotExist) {
		if localDest, ok := s.blobs.LocalPath(bookKey); ok {
			if info, lerr := os.Lstat(localDest); lerr == nil && info.IsDir() {
				return model.Book{}, false, false, apperr.Conflict("library file path is a directory")
			}
		}
		if _, err := s.blobs.PutFromFile(ctx, bookKey, src, blobstore.PutOptions{
			ContentType:    format.MIME(),
			MoveSource:     owned,
			HardlinkSource: !owned,
		}); err != nil {
			s.deleteBlobBestEffort(bookKey)
			return model.Book{}, false, false, err
		}
		placedNewFile = true
	} else {
		return model.Book{}, false, false, statErr
	}

	var staged *stagedCover
	var queuedScrape bool
	var createdNewWork bool
	var alreadyExisted bool
	preparedCovers := map[string]*preparedCover{}
	defer func() {
		for _, pre := range preparedCovers {
			if pre != nil && pre.createdKey != "" {
				if staged == nil || staged.createdKey != pre.createdKey {
					s.deleteBlobBestEffort(pre.createdKey)
				}
			}
		}
	}()
	if len(coverData) > 0 && coverExt != "" {
		seedCoverWorkID := newWorkID
		if opts.WorkID != "" {
			seedCoverWorkID = opts.WorkID
		} else if len(precollectIDs) == 1 {
			seedCoverWorkID = precollectIDs[0]
		}
		pre, perr := s.prepareCoverFile(ctx, seedCoverWorkID, coverData, coverExt)
		if perr != nil {
			if placedNewFile {
				s.deleteBlobBestEffort(bookKey)
			}
			return model.Book{}, false, false, perr
		}
		preparedCovers[seedCoverWorkID] = pre
	}

	for {
		var extraWorkID string
		var needCoverWorkID string
		staged = nil
		queuedScrape = false
		createdNewWork = false
		alreadyExisted = false

		err = s.st.Tx(ctx, func(q *db.Queries) error {
			// Re-check inside Tx to eliminate any TOCTOU on explicit WorkID or external-process concurrent insert.
			if existingLB, err := q.GetLibraryBook(ctx, hash); err == nil {
				alreadyExisted = true
				if opts.WorkID != "" && existingLB.WorkID != opts.WorkID {
					return apperr.Conflict("file already belongs to another work")
				}
				return nil
			} else if !store.IsNotFound(err) {
				return err
			}

			var targetWork *db.Work
			var existingFiles []db.LibraryBook
			if opts.WorkID != "" {
				w, err := q.GetWork(ctx, opts.WorkID)
				if store.IsNotFound(err) {
					return apperr.NotFound("no such work")
				}
				if err != nil {
					return err
				}
				files, err := q.ListLibraryBooksByWork(ctx, w.ID)
				if err != nil {
					return err
				}
				targetWork = &w
				existingFiles = files
			} else {
				matchedW, matchedFiles, err := findAutoGroupWorkTx(ctx, q, ingestCandidate{
					format:           lb.Format,
					originalFilename: lb.OriginalFilename,
					title:            candWork.Title,
					normTitle:        candWork.NormTitle,
					normAuthor:       candWork.NormAuthor,
					series:           candWork.Series,
					seriesIndex:      candWork.SeriesIndex,
					isbn:             candWork.Isbn,
					workType:         candWork.WorkType,
				})
				if err != nil {
					return err
				}
				targetWork = matchedW
				existingFiles = matchedFiles
			}

			if targetWork != nil && !lockedWorkIDs[targetWork.ID] {
				extraWorkID = targetWork.ID
				return errRetryLock
			}

			var allWorkFiles []db.LibraryBook
			if targetWork == nil {
				createdNewWork = true
				w := candWork
				w.ID = newWorkID
				w.PrimaryHash = lb.Hash
				w.PinnedHash = nil
				if len(coverData) > 0 && coverExt != "" {
					pre := preparedCovers[w.ID]
					if pre == nil {
						needCoverWorkID = w.ID
						return errNeedCoverStage
					}
					staged = s.applyPreparedCover(&w, pre)
				}
				if err := q.InsertWork(ctx, insertWorkParams(&w)); err != nil {
					return err
				}
				lb.WorkID = w.ID
				if err := q.InsertLibraryBook(ctx, insertBookParams(&lb)); err != nil {
					return err
				}
				targetWork = &w
				allWorkFiles = []db.LibraryBook{lb}
				if s.autoScrape {
					if err := q.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
						WorkID:      w.ID,
						NextRunAt:   now,
						UpdatedAt:   now,
						StaleBefore: now - scrapeJobLeaseMs,
					}); err != nil {
						return err
					}
					queuedScrape = true
				}
			} else {
				createdNewWork = false
				lb.WorkID = targetWork.ID
				if err := q.InsertLibraryBook(ctx, insertBookParams(&lb)); err != nil {
					return err
				}
				allFiles := append(existingFiles, lb)
				allWorkFiles = allFiles
				newPrimary, validPin := PickBestWorkFile(allFiles, targetWork.PinnedHash)
				primaryChanged := newPrimary != targetWork.PrimaryHash || !ptrStrEq(validPin, targetWork.PinnedHash)
				targetWork.PrimaryHash = newPrimary
				targetWork.PinnedHash = validPin

				// Fill empty unlocked fields on targetWork from the newly attached file (and apply pre-staged cover).
				fillMeta := workToMetadata(&candWork, coverData, coverExt)
				written := writableWithSource(targetWork, AllFields, applyFill, candWork.MetadataSource)
				extraWebnovel := fillMeta.Webnovel != nil && targetWork.Webnovel == nil &&
					targetWork.WorkType == string(model.WorkTypeWebnovel)
				metaChanged := len(written) > 0 || extraWebnovel
				coverMode := int64(0)
				if metaChanged {
					for _, f := range written {
						if f == model.MetadataFieldCover {
							pre := preparedCovers[targetWork.ID]
							if pre == nil {
								needCoverWorkID = targetWork.ID
								return errNeedCoverStage
							}
							staged = s.applyPreparedCover(targetWork, pre)
							coverMode = 1
							continue
						}
						set(targetWork, &fillMeta, f)
					}
					if extraWebnovel && targetWork.Webnovel == nil {
						b, _ := json.Marshal(fillMeta.Webnovel)
						targetWork.Webnovel = new(string(b))
					}
					if targetWork.Isbn != "" && (targetWork.WorkType == "" || targetWork.WorkType == string(model.WorkTypeUnknown)) {
						targetWork.WorkType = string(model.WorkTypePublished)
					}
					refreshWorkNorms(targetWork)
					if candWork.MetadataSource != "" {
						RecordFieldSources(targetWork, written, candWork.MetadataSource)
						targetWork.MetadataSource = candWork.MetadataSource
					}
					targetWork.UpdatedAt = now
					if err := q.UpdateWorkMetadata(ctx, updateWorkParams(targetWork)); err != nil {
						return err
					}
				} else if primaryChanged {
					if err := q.UpdateWorkPrimary(ctx, db.UpdateWorkPrimaryParams{
						PrimaryHash: targetWork.PrimaryHash,
						PinnedHash:  targetWork.PinnedHash,
						UpdatedAt:   targetWork.UpdatedAt,
						ID:          targetWork.ID,
					}); err != nil {
						return err
					}
				}
				if metaChanged {
					if err := propagateWork(ctx, q, targetWork, "", "", now, coverMode); err != nil {
						return err
					}
				}
				if s.autoScrape && (HasCoreMetadataGaps(targetWork) || (hasEmptyUnlockedFields(targetWork) && metaChanged)) {
					if err := q.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
						WorkID:      targetWork.ID,
						NextRunAt:   now,
						UpdatedAt:   now,
						StaleBefore: now - scrapeJobLeaseMs,
					}); err != nil {
						return err
					}
					queuedScrape = true
				}
			}

			if opts.AddedBy != "" && opts.Shelf != "" && opts.AddedBy != opts.SkipProjection {
				if err := ingestShelfProjectionTx(ctx, q, targetWork, &lb, allWorkFiles, opts.AddedBy, opts.Shelf, now); err != nil {
					return err
				}
			}
			return nil
		})
		if errors.Is(err, errRetryLock) && extraWorkID != "" {
			releaseLocks()
			lockKeys = append(lockKeys, extraWorkID)
			lockedWorkIDs[extraWorkID] = true
			unlock = s.lockMany(lockKeys...)
			unlocked = false
			continue
		}
		if errors.Is(err, errNeedCoverStage) && needCoverWorkID != "" {
			pre, perr := s.prepareCoverFile(ctx, needCoverWorkID, coverData, coverExt)
			if perr != nil {
				err = perr
				break
			}
			preparedCovers[needCoverWorkID] = pre
			continue
		}
		break
	}
	if err != nil {
		staged.abort()
		if !alreadyExisted && placedNewFile {
			s.deleteBlobBestEffort(bookKey)
		}
		return model.Book{}, false, false, err
	}
	if alreadyExisted {
		releaseLocks()
		return s.completeExistingIngest(ctx, hash, size, incomingSHA256, opts)
	}
	if err := staged.commit(); err != nil {
		return model.Book{}, false, false, err
	}
	releaseLocks()
	if !s.IsRemoteStorage() && s.hotCache != nil && s.hotCache.Enabled() {
		warmSrc := dest
		if _, statErr := os.Stat(src); statErr == nil {
			warmSrc = src
		}
		s.hotCache.StoreFromLocalFile(hash, warmSrc, size, IsCompressibleTextMIME(format.MIME()))
	}
	if queuedScrape && !opts.DeferScrapeWake {
		s.WakeScrape()
	}
	b, err := s.GetByHash(ctx, opts.AddedBy, hash)
	return b, true, createdNewWork, err
}

func (s *Service) precollectAutoGroupWorkIDs(ctx context.Context, candWork *db.Work) ([]string, error) {
	var ids []string
	if candWork.Isbn != "" && candWork.WorkType != string(model.WorkTypeWebnovel) {
		ws, err := s.st.Q.GetWorksByISBN(ctx, candWork.Isbn)
		if err != nil {
			return nil, err
		}
		for i := range ws {
			ids = append(ids, ws[i].ID)
		}
	}
	if candWork.NormTitle != "" && candWork.NormAuthor != "" {
		ws, err := s.st.Q.GetWorksByNormTitleAuthor(ctx, db.GetWorksByNormTitleAuthorParams{
			NormTitle:  candWork.NormTitle,
			NormAuthor: candWork.NormAuthor,
		})
		if err != nil {
			return nil, err
		}
		for i := range ws {
			ids = append(ids, ws[i].ID)
		}
	}
	return ids, nil
}

func (s *Service) completeExistingIngest(ctx context.Context, hash string, incomingSize int64, incomingSHA256 string, opts IngestOptions) (model.Book, bool, bool, error) {
	if err := s.verifyExistingFileIntegrity(ctx, hash, incomingSize, incomingSHA256); err != nil {
		return model.Book{}, false, false, err
	}
	if err := s.fillFromSeed(ctx, hash, opts.SeedMetadata, opts.SeedCover, opts.SeedCoverExt, opts.SeedSource); err != nil {
		return model.Book{}, false, false, err
	}
	now := time.Now().UnixMilli()
	var queuedScrape bool
	if err := s.st.Tx(ctx, func(q *db.Queries) error {
		latest, err := q.GetLibraryBookWithWork(ctx, hash)
		if err != nil {
			return err
		}
		if s.autoScrape && HasCoreMetadataGaps(&latest.Work) {
			if err := q.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
				WorkID:      latest.Work.ID,
				NextRunAt:   now,
				UpdatedAt:   now,
				StaleBefore: now - scrapeJobLeaseMs,
			}); err != nil {
				return err
			}
			queuedScrape = true
		}
		if opts.AddedBy != "" && opts.Shelf != "" && opts.AddedBy != opts.SkipProjection {
			allFiles, err := q.ListLibraryBooksByWork(ctx, latest.Work.ID)
			if err != nil {
				return err
			}
			return ingestShelfProjectionTx(ctx, q, &latest.Work, &latest.LibraryBook, allFiles, opts.AddedBy, opts.Shelf, now)
		}
		return nil
	}); err != nil {
		return model.Book{}, false, false, err
	}
	if queuedScrape && !opts.DeferScrapeWake {
		s.WakeScrape()
	}
	b, err := s.GetByHash(ctx, opts.AddedBy, hash)
	return b, false, false, err
}

func (s *Service) verifyExistingFileIntegrity(ctx context.Context, hash string, incomingSize int64, incomingSHA256 string) error {
	unlock := s.lock(hash)
	defer unlock()

	existing, err := s.st.Q.GetLibraryBook(ctx, hash)
	if store.IsNotFound(err) {
		return apperr.NotFound("no such book")
	}
	if err != nil {
		return err
	}
	if existing.Size != incomingSize {
		return apperr.Conflict("partial MD5 collision: existing book has different file size")
	}
	existingSHA := existing.FullSha256
	if existingSHA == "" {
		diskSHA, err := s.sha256Blob(ctx, blobstore.BookKey(existing.Hash, existing.FileName))
		if err != nil {
			return err
		}
		existingSHA = diskSHA
		if err := s.st.WQ.SetLibraryBookFullSha256(ctx, db.SetLibraryBookFullSha256Params{
			FullSha256: existingSHA,
			Hash:       hash,
		}); err != nil {
			return err
		}
	}
	if existingSHA != incomingSHA256 {
		return apperr.Conflict("partial MD5 collision: existing book has different content")
	}
	return nil
}

// ingestShelfProjectionTx applies `opts.Shelf` during `IngestFile`/`IngestReader`.
//   - When the user already has a live Readest `books` row on this work, it updates the existing live row(s)
//     rather than materializing duplicate Readest shelf cards for secondary formats;
//   - When `lb.Format` is `CBR` on a mixed work with a Readest-openable sibling file (e.g. PDF/EPUB), it
//     materializes the best Readest-openable sibling onto the requested shelf (pure-CBR works stay unmaterialized).
func ingestShelfProjectionTx(ctx context.Context, q *db.Queries, w *db.Work, lb *db.LibraryBook, allWorkFiles []db.LibraryBook, userID, shelf string, now int64) error {
	wantShelf := NormalizeShelf(shelf)
	if wantShelf == "" {
		return nil
	}
	liveRows, err := q.LiveUserWorkFiles(ctx, db.LiveUserWorkFilesParams{
		UserID:  userID,
		WorkIds: []string{w.ID},
	})
	if err != nil {
		return err
	}
	if len(liveRows) > 0 {
		clock := maxGroupClock(now, liveRows)
		gid, gname := new(GroupID(wantShelf)), new(wantShelf)
		if _, err := q.SetWorkLiveBooksGroup(ctx, db.SetWorkLiveBooksGroupParams{
			GroupID:   gid,
			GroupName: gname,
			Clock:     &clock,
			SyncedAt:  now,
			UserID:    userID,
			WorkID:    w.ID,
		}); err != nil {
			return err
		}
		return SyncWorkStateTx(ctx, q, userID, w.ID, now)
	}
	targetLB := lb
	if !ReadestCanOpen(lb.Format) {
		targetLB = PickBestReadestFile(allWorkFiles, w.PinnedHash)
		if targetLB == nil {
			return nil
		}
	}
	var uwsPtr *db.UserWorkState
	if uws, uerr := q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: userID, WorkID: w.ID}); uerr == nil {
		uwsPtr = &uws
	} else if !store.IsNotFound(uerr) {
		return uerr
	}
	return materializeUserWorkBookTx(ctx, q, w, targetLB, liveRows, uwsPtr, userID, stateMutation{
		shelfSet:     true,
		wantShelf:    wantShelf,
		convergeWork: true,
	}, now)
}

func workToMetadata(w *db.Work, cover []byte, coverExt string) Metadata {
	m := Metadata{
		Title:       w.Title,
		Authors:     decodeList(w.Authors),
		Series:      w.Series,
		SeriesIndex: w.SeriesIndex,
		Description: w.Description,
		Publisher:   w.Publisher,
		Published:   w.Published,
		Language:    w.Language,
		ISBN:        w.Isbn,
		Tags:        decodeList(w.Tags),
		WorkType:    model.WorkType(w.WorkType),
		Cover:       cover,
		CoverExt:    coverExt,
	}
	if w.Webnovel != nil {
		var wn model.WebnovelInfo
		if json.Unmarshal([]byte(*w.Webnovel), &wn) == nil {
			m.Webnovel = &wn
		}
	}
	return m
}

// applySeedToNewWork overlays non-empty external metadata onto a newly constructed work so external
// structured metadata (especially for TXT without embedded tags) is not overwritten by filename parsing.
func applySeedToNewWork(w *db.Work, seed *Metadata) {
	if seed == nil {
		return
	}
	if t := strings.TrimSpace(seed.Title); t != "" {
		w.Title = t
	}
	if authors := cleanList(seed.Authors); len(authors) > 0 {
		w.Authors = encodeList(authors)
	}
	if ser := strings.TrimSpace(seed.Series); ser != "" {
		w.Series = ser
	}
	if seed.SeriesIndex != nil {
		w.SeriesIndex = seed.SeriesIndex
	}
	if d := strings.TrimSpace(seed.Description); d != "" {
		w.Description = d
	}
	if pub := strings.TrimSpace(seed.Publisher); pub != "" {
		w.Publisher = pub
	}
	if pubd := strings.TrimSpace(seed.Published); pubd != "" {
		w.Published = pubd
	}
	if lang := strings.TrimSpace(seed.Language); lang != "" {
		w.Language = lang
	}
	if isbn, ok := NormalizeISBN(seed.ISBN); ok {
		w.Isbn = isbn
	}
	if tags := cleanList(seed.Tags); len(tags) > 0 {
		w.Tags = encodeList(tags)
	}
	if seed.WorkType != "" && seed.WorkType != model.WorkTypeUnknown {
		w.WorkType = string(seed.WorkType)
	}
	if seed.Webnovel != nil {
		if w.WorkType == "" || w.WorkType == string(model.WorkTypeUnknown) {
			w.WorkType = string(model.WorkTypeWebnovel)
		}
		if w.WorkType == string(model.WorkTypeWebnovel) {
			b, _ := json.Marshal(seed.Webnovel)
			w.Webnovel = new(string(b))
		}
	}
}

const scrapeJobLeaseMs = int64((10 * time.Minute) / time.Millisecond)

// workCoverPropagateMode returns the tri-state cover_mode for PropagateWorkMetadata:
// -1 clears Readest cover_hash when the work has no cover file;
// 1 updates cover_hash when both CoverFile and CoverHash are present;
// 0 preserves existing Readest cover_hash when CoverFile exists without a stored CoverHash.
func workCoverPropagateMode(w *db.Work) int64 {
	if w.CoverFile == "" {
		return -1
	}
	if w.CoverHash != "" {
		return 1
	}
	return 0
}

func insertWorkParams(w *db.Work) db.InsertWorkParams {
	return db.InsertWorkParams{
		ID: w.ID, PrimaryHash: w.PrimaryHash, PinnedHash: w.PinnedHash, Title: w.Title, Authors: w.Authors,
		NormTitle: w.NormTitle, NormAuthor: w.NormAuthor, Series: w.Series, SeriesIndex: w.SeriesIndex,
		Description: w.Description, Publisher: w.Publisher, Published: w.Published, Language: w.Language,
		Isbn: w.Isbn, Tags: w.Tags, WorkType: w.WorkType, Webnovel: w.Webnovel, CoverFile: w.CoverFile,
		CoverHash: w.CoverHash, LockedFields: w.LockedFields, MetadataSource: w.MetadataSource,
		FieldSources: w.FieldSources, CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt,
	}
}

func insertBookParams(lb *db.LibraryBook) db.InsertLibraryBookParams {
	return db.InsertLibraryBookParams{
		Hash: lb.Hash, WorkID: lb.WorkID, Format: lb.Format, Size: lb.Size, FileName: lb.FileName,
		OriginalFilename: lb.OriginalFilename, FilenameMd5: lb.FilenameMd5, FullSha256: lb.FullSha256,
		PageCount: lb.PageCount, AddedBy: lb.AddedBy, CreatedAt: lb.CreatedAt, UpdatedAt: lb.UpdatedAt,
	}
}

func (s *Service) bookPath(lb *db.LibraryBook) string {
	return filepath.Join(s.libDir, lb.Hash[:2], lb.Hash, lb.FileName)
}

// workCoverPath resolves a cover filename into its 256-way hex-sharded directory (`covers/<coverFile[:2]>/<coverFile>`).
// Because prepareCoverFile strips the `wk_` prefix from work IDs (`<32hex>-<coverHash16>.<ext>`), both migrated
// covers (`<bookHash>-<coverHash16>.<ext>`) and runtime covers shard uniformly across 256 directories.
func (s *Service) workCoverPath(coverFile string) string {
	if len(coverFile) < 2 {
		return filepath.Join(s.coverDir, coverFile)
	}
	return filepath.Join(s.coverDir, coverFile[:2], coverFile)
}

type stagedCover struct {
	svc          *Service
	createdKey   string
	oldKey       string
	oldCoverHash string
}

func (c *stagedCover) commit() error {
	if c == nil || c.svc == nil {
		return nil
	}
	if c.createdKey != "" {
		c.svc.thumbs.deleteNegByBlobKey(c.createdKey)
	}
	if c.oldKey != "" && c.oldKey != c.createdKey {
		c.svc.deleteBlobBestEffort(c.oldKey)
		c.svc.evictCoverCache(c.oldKey, c.oldCoverHash)
	}
	return nil
}

func (c *stagedCover) abort() {
	if c != nil && c.svc != nil && c.createdKey != "" {
		c.svc.deleteBlobBestEffort(c.createdKey)
	}
}

var errNeedCoverStage = errors.New("library: stage cover outside tx")

type preparedCover struct {
	workID     string
	name       string
	coverHash  string
	key        string
	createdKey string
}

func (s *Service) prepareCoverFile(ctx context.Context, workID string, data []byte, ext string) (*preparedCover, error) {
	sum := sha256.Sum256(data)
	coverHash := hex.EncodeToString(sum[:8])
	workHex := strings.TrimPrefix(workID, "wk_")
	name := workHex + "-" + coverHash + "." + ext
	key := blobstore.CoverKey(name)
	if _, statErr := s.blobs.Stat(ctx, key); statErr == nil {
		return &preparedCover{workID: workID, name: name, coverHash: coverHash, key: key}, nil
	} else if !errors.Is(statErr, blobstore.ErrNotExist) && !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	if err := s.blobs.Put(ctx, key, bytes.NewReader(data), int64(len(data)), blobstore.PutOptions{
		ContentType: CoverMIME(name),
		NoClobber:   true,
	}); err != nil {
		if errors.Is(err, blobstore.ErrAlreadyExists) {
			return &preparedCover{workID: workID, name: name, coverHash: coverHash, key: key}, nil
		}
		return nil, err
	}
	s.thumbs.putSize(key, int64(len(data)))
	return &preparedCover{workID: workID, name: name, coverHash: coverHash, key: key, createdKey: key}, nil
}

func (s *Service) applyPreparedCover(w *db.Work, pre *preparedCover) *stagedCover {
	oldKey := ""
	oldHash := ""
	if w.CoverFile != "" && w.CoverFile != pre.name {
		oldKey = blobstore.CoverKey(w.CoverFile)
		oldHash = w.CoverHash
	}
	// Always adopt pre.createdKey (even when w.CoverFile == pre.name, e.g. healing a missing
	// cover blob for the same content-addressed key) so deferred cleanup never deletes it.
	created := pre.createdKey
	w.CoverFile, w.CoverHash = pre.name, pre.coverHash
	return &stagedCover{svc: s, createdKey: created, oldKey: oldKey, oldCoverHash: oldHash}
}

func (s *Service) sha256Blob(ctx context.Context, key string) (string, error) {
	rc, _, err := s.blobs.Open(ctx, key)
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

// bookBlobLocks is a process-wide leaf hash-sharded lock shared between library post-commit
// book blob deletions and serial book publishes so a slow S3 DELETE can never race with a
// concurrent same-hash re-import. Callers must treat it strictly as a leaf lock.
var bookBlobLocks [256]sync.Mutex

// LockBookHash acquires the leaf mutex shard for bookHash and returns its unlock function.
func LockBookHash(bookHash string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(bookHash))
	mu := &bookBlobLocks[h.Sum32()%uint32(len(bookBlobLocks))]
	mu.Lock()
	return mu.Unlock
}

func (s *Service) deleteBookBlobIfUnreferenced(hash, fileName string) {
	unlockBlob := LockBookHash(hash)
	defer unlockBlob()
	checkCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, qerr := s.st.Q.GetLibraryBook(checkCtx, hash)
	cancel()
	if qerr == nil {
		// A concurrent re-import already inserted a new row for this hash; keep its blob intact.
		return
	}
	s.deleteBlobBestEffort(blobstore.BookKey(hash, fileName))
	s.hotCache.Delete(hash)
}

func (s *Service) deleteBlobBestEffort(key string) {
	if s == nil || s.blobs == nil || key == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.blobs.Delete(ctx, key); err != nil {
		slog.Warn("library: best-effort blob delete failed", "key", key, "err", err)
	}
}

// parseStoredBook parses embedded metadata and cover from an already-ingested book.
// Degrades to empty Metadata{} ONLY when the underlying object does not exist; any
// transient S3 or I/O failure is returned so callers abort rather than commit stripped works.
func (s *Service) parseStoredBook(ctx context.Context, lb *db.LibraryBook) (Metadata, error) {
	bookKey := blobstore.BookKey(lb.Hash, lb.FileName)
	if p, ok := s.blobs.LocalPath(bookKey); ok {
		if _, err := os.Stat(p); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return Metadata{}, nil
			}
			return Metadata{}, err
		}
		return Parse(ctx, p, Format(lb.Format), lb.OriginalFilename), nil
	}
	openFn := func(fctx context.Context) (io.ReadCloser, error) {
		rc, _, err := s.blobs.Open(fctx, bookKey)
		return rc, err
	}
	if s.hotCache != nil && s.hotCache.Enabled() {
		bp, rel, ok, err := s.hotCache.ResolveLocalPath(ctx, lb.Hash, lb.Size, openFn)
		if err != nil {
			if errors.Is(err, blobstore.ErrNotExist) || errors.Is(err, os.ErrNotExist) {
				return Metadata{}, nil
			}
			return Metadata{}, err
		}
		if ok {
			defer rel()
			return Parse(ctx, bp, Format(lb.Format), lb.OriginalFilename), nil
		}
	}
	rc, _, err := s.blobs.Open(ctx, bookKey)
	if err != nil {
		if errors.Is(err, blobstore.ErrNotExist) || errors.Is(err, os.ErrNotExist) {
			return Metadata{}, nil
		}
		return Metadata{}, err
	}
	defer rc.Close()
	tmp, err := os.CreateTemp(s.tmpDir, "reparse-*")
	if err != nil {
		return Metadata{}, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, rc); err != nil {
		_ = tmp.Close()
		return Metadata{}, err
	}
	if err := tmp.Close(); err != nil {
		return Metadata{}, err
	}
	return Parse(ctx, tmpPath, Format(lb.Format), lb.OriginalFilename), nil
}

// File locates a book file or cover for download.
type File struct {
	Path     string // non-empty in local mode; empty in S3 mode
	BlobKey  string // canonical 1:1 storage key (library/..., covers/..., objects/...)
	Name     string // download file name
	MIME     string
	Size     int64
	Modified time.Time
	Hash     string
	HotCache *HotCache
}

// BookFile returns the stored physical file of a book hash.
func (s *Service) BookFile(ctx context.Context, hash string) (File, error) {
	lb, err := s.row(ctx, hash)
	if err != nil {
		return File{}, err
	}
	name := lb.OriginalFilename
	if name == "" {
		name = lb.FileName
	}
	key := blobstore.BookKey(lb.Hash, lb.FileName)
	f := File{
		BlobKey:  key,
		Name:     name,
		MIME:     Format(lb.Format).MIME(),
		Size:     lb.Size,
		Modified: time.UnixMilli(lb.CreatedAt),
		Hash:     lb.Hash,
	}
	if p, ok := s.blobs.LocalPath(key); ok {
		f.Path = p
		f.HotCache = s.hotCache
	}
	return f, nil
}

// CoverMIME maps a cover file name to its image MIME type.
func CoverMIME(coverFile string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(coverFile), "."))
	switch ext {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	}
	return "image/jpeg"
}

func coverMIME(coverFile string) string { return CoverMIME(coverFile) }

func (s *Service) loadWorkCoverMeta(ctx context.Context, hash string) (File, string, error) {
	f, _, _, coverHash, err := s.loadWorkCoverMetaWithWorkID(ctx, hash)
	return f, coverHash, err
}

func (s *Service) loadWorkCoverMetaWithWorkID(ctx context.Context, hash string) (File, string, string, string, error) {
	row, err := s.st.Q.GetLibraryBookWithWork(ctx, hash)
	if store.IsNotFound(err) {
		var workID, coverFile, coverHash string
		var updatedAt int64
		werr := s.st.R.QueryRowContext(ctx,
			`SELECT id, cover_file, cover_hash, updated_at FROM works WHERE primary_hash = ? AND work_type = 'audiobook' LIMIT 1`,
			hash).Scan(&workID, &coverFile, &coverHash, &updatedAt)
		if errors.Is(werr, sql.ErrNoRows) {
			return File{}, "", "", "", apperr.NotFound("no such book")
		}
		if werr != nil {
			return File{}, "", "", "", werr
		}
		if coverFile == "" {
			return File{}, "", "", "", apperr.NotFound("book has no cover")
		}
		ext := strings.TrimPrefix(filepath.Ext(coverFile), ".")
		key := blobstore.CoverKey(coverFile)
		f := File{
			BlobKey:  key,
			Name:     "cover." + ext,
			MIME:     CoverMIME(coverFile),
			Modified: time.UnixMilli(updatedAt),
		}
		if p, ok := s.blobs.LocalPath(key); ok {
			f.Path = p
		}
		return f, workID, coverFile, coverHash, nil
	}
	if err != nil {
		return File{}, "", "", "", err
	}
	w := row.Work
	if w.CoverFile == "" {
		return File{}, "", "", "", apperr.NotFound("book has no cover")
	}
	ext := strings.TrimPrefix(filepath.Ext(w.CoverFile), ".")
	key := blobstore.CoverKey(w.CoverFile)
	f := File{
		BlobKey:  key,
		Name:     "cover." + ext,
		MIME:     CoverMIME(w.CoverFile),
		Modified: time.UnixMilli(w.UpdatedAt),
	}
	if p, ok := s.blobs.LocalPath(key); ok {
		f.Path = p
	}
	return f, w.ID, w.CoverFile, w.CoverHash, nil
}

// CoverFile returns the stored cover metadata of the work owning hash using DB-only state (zero disk I/O).
func (s *Service) CoverFile(ctx context.Context, hash string) (File, string, error) {
	return s.loadWorkCoverMeta(ctx, hash)
}

// CoverMIMEs resolves cover image MIME types for a batch of book hashes (used by OPDS feeds).
func (s *Service) CoverMIMEs(ctx context.Context, hashes []string) (map[string]string, error) {
	if len(hashes) > 5000 {
		return nil, apperr.BadRequest("hashes length exceeds max 5000")
	}
	out := make(map[string]string, len(hashes))
	const batch = 500
	for start := 0; start < len(hashes); start += batch {
		rows, err := s.st.Q.GetLibraryBooksWithWorkByHashes(ctx, hashes[start:min(start+batch, len(hashes))])
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.Work.CoverFile != "" {
				out[r.LibraryBook.Hash] = coverMIME(r.Work.CoverFile)
			}
		}
	}
	return out, nil
}

// HasBook reports whether hash is in the library.
func (s *Service) HasBook(ctx context.Context, hash string) (bool, error) {
	_, err := s.st.Q.GetLibraryBook(ctx, hash)
	if store.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// HasWork reports whether workID exists in works.
func (s *Service) HasWork(ctx context.Context, workID string) (bool, error) {
	if !IsWorkID(workID) {
		return false, nil
	}
	_, err := s.st.Q.GetWork(ctx, workID)
	if store.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// WorkIDForHash returns the workID owning hash, or 404 NotFound when hash is not in the library.
func (s *Service) WorkIDForHash(ctx context.Context, hash string) (string, error) {
	lb, err := s.row(ctx, hash)
	if err != nil {
		return "", err
	}
	return lb.WorkID, nil
}

func (s *Service) row(ctx context.Context, hash string) (db.LibraryBook, error) {
	lb, err := s.st.Q.GetLibraryBook(ctx, hash)
	if store.IsNotFound(err) {
		return lb, apperr.NotFound("no such book")
	}
	return lb, err
}

type workBookBlob struct {
	hash     string
	fileName string
}

type queryRows interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// listAllWorkBookBlobs returns EVERY library_books row for workID, including superseded
// serial revisions (superseded_at IS NOT NULL), so deleting a work never orphans blobs.
func listAllWorkBookBlobs(ctx context.Context, q queryRows, workID string) ([]workBookBlob, error) {
	rows, err := q.QueryContext(ctx, `SELECT hash, file_name FROM library_books WHERE work_id = ?`, workID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []workBookBlob
	for rows.Next() {
		var item workBookBlob
		if err := rows.Scan(&item.hash, &item.fileName); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// Delete removes a single physical file (`hash`) from the library:
//   - If sibling files remain in its work, the work's primary_hash is recomputed (clearing pinned_hash if it
//     pointed to `hash`), users whose only live Readest `books` row was `hash` have their shelf/status
//     materialized onto the surviving representative file, `kosync_links` for `hash` are deleted, `books` rows
//     for `hash` are tombstoned, and `SyncWorkStateTx` converges every affected user's work state;
//   - If `hash` was the last active file of its work, the work row (cover and any superseded serial revisions)
//     are also removed;
//   - All storage deletions execute strictly AFTER the DB transaction commits.
func (s *Service) Delete(ctx context.Context, hash string) error {
	for {
		var preWorkID string
		if lb0, err := s.st.Q.GetLibraryBook(ctx, hash); err == nil {
			preWorkID = lb0.WorkID
		} else if !store.IsNotFound(err) {
			return err
		}

		keys := []string{hash}
		lockedHashes := map[string]bool{hash: true}
		if preWorkID != "" {
			keys = append(keys, preWorkID)
			preAll, err := listAllWorkBookBlobs(ctx, s.st.R, preWorkID)
			if err != nil {
				return err
			}
			for _, f := range preAll {
				if !lockedHashes[f.hash] {
					keys = append(keys, f.hash)
					lockedHashes[f.hash] = true
				}
			}
		}

		unlock := s.lockMany(keys...)
		var blobsToRemove []workBookBlob
		var coverKeyToRemove string
		var coverHashToRemove string

		err := s.st.TxRaw(ctx, func(tx *sql.Tx, q *db.Queries) error {
			pair, err := q.GetLibraryBookWithWork(ctx, hash)
			if store.IsNotFound(err) {
				return apperr.NotFound("no such book")
			}
			if err != nil {
				return err
			}
			if pair.Work.ID != preWorkID {
				return errRetryLock
			}
			lb, w := pair.LibraryBook, pair.Work
			now := time.Now().UnixMilli()

			allFiles, err := q.ListLibraryBooksByWork(ctx, w.ID)
			if err != nil {
				return err
			}
			surviving := make([]db.LibraryBook, 0, len(allFiles))
			for i := range allFiles {
				if allFiles[i].Hash != hash {
					surviving = append(surviving, allFiles[i])
				}
			}

			if len(surviving) > 0 {
				blobsToRemove = []workBookBlob{{hash: lb.Hash, fileName: lb.FileName}}
				affectedUsers, err := collectWorkAffectedUsersTx(ctx, q, w.ID)
				if err != nil {
					return err
				}
				if w.PinnedHash != nil && *w.PinnedHash == hash {
					w.PinnedHash = nil
				}
				w.PrimaryHash, w.PinnedHash = PickBestWorkFile(surviving, w.PinnedHash)
				if err := q.UpdateWorkPrimary(ctx, db.UpdateWorkPrimaryParams{
					PrimaryHash: w.PrimaryHash,
					PinnedHash:  w.PinnedHash,
					UpdatedAt:   now,
					ID:          w.ID,
				}); err != nil {
					return err
				}
				if err := preserveOrphanedWorkShelvesTx(ctx, q, &w, surviving, hash, now); err != nil {
					return err
				}
				if err := q.DeleteKosyncLinksByBookHash(ctx, hash); err != nil {
					return err
				}
				if err := q.TombstoneLibraryBook(ctx, db.TombstoneLibraryBookParams{Now: &now, BookHash: hash}); err != nil {
					return err
				}
				if _, err := q.DeleteLibraryBook(ctx, hash); err != nil {
					return err
				}
				for _, uid := range affectedUsers {
					if err := SyncWorkStateTx(ctx, q, uid, w.ID, now); err != nil {
						return err
					}
				}
				return nil
			}

			// Deleting the last active book deletes the entire work; collect every row
			// (including superseded serial versions) before removing DB rows.
			allBlobs, err := listAllWorkBookBlobs(ctx, tx, w.ID)
			if err != nil {
				return err
			}
			for _, f := range allBlobs {
				if !lockedHashes[f.hash] {
					return errRetryLock
				}
			}
			blobsToRemove = allBlobs
			if w.CoverFile != "" {
				coverKeyToRemove = blobstore.CoverKey(w.CoverFile)
				coverHashToRemove = w.CoverHash
			}
			if err := q.DeleteKosyncLinksByWork(ctx, w.ID); err != nil {
				return err
			}
			if err := q.TombstoneWorkBooks(ctx, db.TombstoneWorkBooksParams{Now: &now, WorkID: w.ID}); err != nil {
				return err
			}
			if _, err := q.DeleteLibraryBooksByWork(ctx, w.ID); err != nil {
				return err
			}
			_, err = q.DeleteWork(ctx, w.ID)
			return err
		})
		if errors.Is(err, errRetryLock) {
			unlock()
			continue
		}
		if err != nil {
			unlock()
			return err
		}
		for _, f := range blobsToRemove {
			s.deleteBookBlobIfUnreferenced(f.hash, f.fileName)
		}
		if coverKeyToRemove != "" {
			s.deleteBlobBestEffort(coverKeyToRemove)
			s.evictCoverCache(coverKeyToRemove, coverHashToRemove)
		}
		unlock()
		return nil
	}
}

// DeleteWork deletes an entire work, all of its physical files (including superseded serial revisions)
// and cover, clears `kosync_links`, and tombstones all Readest `books` rows of its files. Locks `workID`
// + every member file `hash` in canonical shard order across the transaction and storage removal, retrying
// if a file was concurrently attached.
func (s *Service) DeleteWork(ctx context.Context, workID string) error {
	if !IsWorkID(workID) {
		return apperr.NotFound("no such work")
	}
	for {
		preFiles, err := listAllWorkBookBlobs(ctx, s.st.R, workID)
		if err != nil {
			return err
		}
		keys := make([]string, 0, 1+len(preFiles))
		keys = append(keys, workID)
		lockedHashes := make(map[string]bool, len(preFiles))
		for i := range preFiles {
			keys = append(keys, preFiles[i].hash)
			lockedHashes[preFiles[i].hash] = true
		}

		unlock := s.lockMany(keys...)
		var filesToRemove []workBookBlob
		var coverKeyToRemove string
		var coverHashToRemove string

		err = s.st.TxRaw(ctx, func(tx *sql.Tx, q *db.Queries) error {
			w, err := q.GetWork(ctx, workID)
			if store.IsNotFound(err) {
				return apperr.NotFound("no such work")
			}
			if err != nil {
				return err
			}
			files, err := listAllWorkBookBlobs(ctx, tx, workID)
			if err != nil {
				return err
			}
			for i := range files {
				if !lockedHashes[files[i].hash] {
					return errRetryLock
				}
			}
			filesToRemove = files
			if w.CoverFile != "" {
				coverKeyToRemove = blobstore.CoverKey(w.CoverFile)
				coverHashToRemove = w.CoverHash
			}
			now := time.Now().UnixMilli()
			if len(files) > 0 {
				if err := q.DeleteKosyncLinksByWork(ctx, workID); err != nil {
					return err
				}
				if err := q.TombstoneWorkBooks(ctx, db.TombstoneWorkBooksParams{Now: &now, WorkID: workID}); err != nil {
					return err
				}
				if _, err := q.DeleteLibraryBooksByWork(ctx, workID); err != nil {
					return err
				}
			}
			_, err = q.DeleteWork(ctx, workID)
			return err
		})
		if errors.Is(err, errRetryLock) {
			unlock()
			continue
		}
		if err != nil {
			unlock()
			return err
		}
		for i := range filesToRemove {
			s.deleteBookBlobIfUnreferenced(filesToRemove[i].hash, filesToRemove[i].fileName)
		}
		if coverKeyToRemove != "" {
			s.deleteBlobBestEffort(coverKeyToRemove)
			s.evictCoverCache(coverKeyToRemove, coverHashToRemove)
		}
		unlock()
		return nil
	}
}

// SetWorkPrimaryFile pins or unpins (when pinnedHash == nil or empty) the primary file of workID,
// returning the updated work view (projected with its representative primary file).
func (s *Service) SetWorkPrimaryFile(ctx context.Context, userID, workID string, pinnedHash *string) (model.Book, error) {
	if !IsWorkID(workID) {
		return model.Book{}, apperr.NotFound("no such work")
	}
	wantPin := ""
	if pinnedHash != nil {
		wantPin = strings.TrimSpace(*pinnedHash)
		if wantPin != "" && !IsHash(wantPin) {
			return model.Book{}, apperr.BadRequest("invalid file hash")
		}
	}
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		w, err := q.GetWork(ctx, workID)
		if store.IsNotFound(err) {
			return apperr.NotFound("no such work")
		}
		if err != nil {
			return err
		}
		files, err := q.ListLibraryBooksByWork(ctx, workID)
		if err != nil {
			return err
		}
		var pinPtr *string
		if wantPin != "" {
			belongs := false
			for i := range files {
				if files[i].Hash == wantPin {
					belongs = true
					break
				}
			}
			if !belongs {
				return apperr.NotFound("file does not belong to this work")
			}
			pinPtr = &wantPin
		}
		primary, validPin := PickBestWorkFile(files, pinPtr)
		now := time.Now().UnixMilli()
		return q.UpdateWorkPrimary(ctx, db.UpdateWorkPrimaryParams{
			PrimaryHash: primary,
			PinnedHash:  validPin,
			UpdatedAt:   now,
			ID:          w.ID,
		})
	})
	if err != nil {
		return model.Book{}, err
	}
	return s.GetWork(ctx, userID, workID)
}

// MoveFile splits hash into a fresh independent work (when targetWorkID == nil or empty) or moves hash into
// targetWorkID ([R1-7], Red-Team #7). Returns the updated single-file Book view (`resp.Hash == hash`).
func (s *Service) MoveFile(ctx context.Context, userID, hash string, targetWorkID *string) (model.Book, error) {
	destID := ""
	if targetWorkID != nil {
		destID = strings.TrimSpace(*targetWorkID)
		if destID != "" && !IsWorkID(destID) {
			return model.Book{}, apperr.BadRequest("invalid targetWorkId")
		}
	}

	pair0, err := s.st.Q.GetLibraryBookWithWork(ctx, hash)
	if store.IsNotFound(err) {
		return model.Book{}, apperr.NotFound("no such book")
	}
	if err != nil {
		return model.Book{}, err
	}
	if destID != "" && destID == pair0.Work.ID {
		return s.GetByHash(ctx, userID, hash)
	}

	// When splitting into a new work, re-parse embedded metadata & cover outside the write transaction.
	var reparsed Metadata
	newWorkID := ""
	if destID == "" {
		reparsed, err = s.parseStoredBook(ctx, &pair0.LibraryBook)
		if err != nil {
			return model.Book{}, err
		}
		newWorkID, err = NewWorkID()
		if err != nil {
			return model.Book{}, err
		}
	}

	for {
		var preWorkAID string
		if lbCur, err := s.st.Q.GetLibraryBook(ctx, hash); err == nil {
			preWorkAID = lbCur.WorkID
		} else if store.IsNotFound(err) {
			return model.Book{}, apperr.NotFound("no such book")
		} else if err != nil {
			return model.Book{}, err
		}
		if destID != "" && destID == preWorkAID {
			return s.GetByHash(ctx, userID, hash)
		}

		unlock := s.lockMany(hash, preWorkAID, destID, newWorkID)
		var preSplitCover *preparedCover
		if destID == "" && len(reparsed.Cover) > 0 && reparsed.CoverExt != "" {
			var cerr error
			preSplitCover, cerr = s.prepareCoverFile(ctx, newWorkID, reparsed.Cover, reparsed.CoverExt)
			if cerr != nil {
				unlock()
				return model.Book{}, cerr
			}
		}
		var staged *stagedCover
		var oldWorkACoverKey string
		var oldWorkACoverHash string
		var queuedScrape bool

		err = s.st.Tx(ctx, func(q *db.Queries) error {
			pair, err := q.GetLibraryBookWithWork(ctx, hash)
			if store.IsNotFound(err) {
				return apperr.NotFound("no such book")
			}
			if err != nil {
				return err
			}
			if pair.Work.ID != preWorkAID {
				return errRetryLock
			}
			lb, workA := pair.LibraryBook, pair.Work
			if destID != "" && destID == workA.ID {
				return nil
			}

			filesA, err := q.ListLibraryBooksByWork(ctx, workA.ID)
			if err != nil {
				return err
			}
			survivingA := make([]db.LibraryBook, 0, len(filesA))
			for i := range filesA {
				if filesA[i].Hash != hash {
					survivingA = append(survivingA, filesA[i])
				}
			}

			if destID == "" && len(survivingA) == 0 {
				return apperr.Conflict("cannot split the only file of a work")
			}

			var workB db.Work
			if destID != "" {
				workB, err = q.GetWork(ctx, destID)
				if store.IsNotFound(err) {
					return apperr.NotFound("no such target work")
				}
				if err != nil {
					return err
				}
			}

			now := time.Now().UnixMilli()
			affectedUsers, err := collectWorkAffectedUsersTx(ctx, q, workA.ID, destID)
			if err != nil {
				return err
			}

			// Step A: Protect workA shelves & recompute workA primary_hash when files survive in workA.
			if len(survivingA) > 0 {
				if err := preserveOrphanedWorkShelvesTx(ctx, q, &workA, survivingA, hash, now); err != nil {
					return err
				}
				if workA.PinnedHash != nil && *workA.PinnedHash == hash {
					workA.PinnedHash = nil
				}
				workA.PrimaryHash, workA.PinnedHash = PickBestWorkFile(survivingA, workA.PinnedHash)
				if err := q.UpdateWorkPrimary(ctx, db.UpdateWorkPrimaryParams{
					PrimaryHash: workA.PrimaryHash,
					PinnedHash:  workA.PinnedHash,
					UpdatedAt:   now,
					ID:          workA.ID,
				}); err != nil {
					return err
				}
			}

			// Step B1: Split into a fresh independent workC.
			if destID == "" {
				title := strings.TrimSpace(reparsed.Title)
				if title == "" {
					title = workA.Title
				}
				if title == "" {
					title = filenameStem(lb.OriginalFilename)
				}
				workC := db.Work{
					ID:           newWorkID,
					PrimaryHash:  lb.Hash,
					PinnedHash:   nil,
					Title:        title,
					Authors:      encodeList(reparsed.Authors),
					Series:       reparsed.Series,
					SeriesIndex:  reparsed.SeriesIndex,
					Description:  reparsed.Description,
					Publisher:    reparsed.Publisher,
					Published:    reparsed.Published,
					Language:     reparsed.Language,
					Isbn:         reparsed.ISBN,
					Tags:         encodeList(reparsed.Tags),
					WorkType:     string(model.WorkTypeUnknown),
					LockedFields: "[]",
					CreatedAt:    now,
					UpdatedAt:    now,
				}
				if workC.Isbn != "" {
					workC.WorkType = string(model.WorkTypePublished)
				}
				refreshWorkNorms(&workC)
				if preSplitCover != nil {
					staged = s.applyPreparedCover(&workC, preSplitCover)
				}
				if err := q.InsertWork(ctx, insertWorkParams(&workC)); err != nil {
					return err
				}
				if err := q.MoveLibraryBookWork(ctx, db.MoveLibraryBookWorkParams{
					WorkID:    workC.ID,
					UpdatedAt: now,
					Hash:      lb.Hash,
				}); err != nil {
					return err
				}
				coverMode := workCoverPropagateMode(&workC)
				if err := propagateWork(ctx, q, &workC, "", "", now, coverMode); err != nil {
					return err
				}
				if s.autoScrape {
					if err := q.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
						WorkID:      workC.ID,
						NextRunAt:   now,
						UpdatedAt:   now,
						StaleBefore: now - scrapeJobLeaseMs,
					}); err != nil {
						return err
					}
					queuedScrape = true
				}
				for _, uid := range affectedUsers {
					if err := SyncWorkStatesTx(ctx, q, uid, []string{workA.ID, workC.ID}, now); err != nil {
						return err
					}
				}
				return nil
			}

			// Step B2: Move into existing workB.
			if err := q.MoveLibraryBookWork(ctx, db.MoveLibraryBookWorkParams{
				WorkID:    workB.ID,
				UpdatedAt: now,
				Hash:      lb.Hash,
			}); err != nil {
				return err
			}
			filesB, err := q.ListLibraryBooksByWork(ctx, workB.ID)
			if err != nil {
				return err
			}
			workB.PrimaryHash, workB.PinnedHash = PickBestWorkFile(filesB, workB.PinnedHash)
			workB.UpdatedAt = now
			if len(survivingA) == 0 {
				// Sole file moved out of workA: complement empty unlocked fields of workB from workA before deleting workA.
				adoptedCover := mergeWorkFieldsFromSource(&workB, &workA)
				if workA.CoverFile != "" && !adoptedCover && workA.CoverFile != workB.CoverFile {
					oldWorkACoverKey = blobstore.CoverKey(workA.CoverFile)
					oldWorkACoverHash = workA.CoverHash
				}
				if err := q.UpdateWorkMetadata(ctx, updateWorkParams(&workB)); err != nil {
					return err
				}
				if _, err := q.DeleteWork(ctx, workA.ID); err != nil {
					return err
				}
			} else {
				if err := q.UpdateWorkPrimary(ctx, db.UpdateWorkPrimaryParams{
					PrimaryHash: workB.PrimaryHash,
					PinnedHash:  workB.PinnedHash,
					UpdatedAt:   now,
					ID:          workB.ID,
				}); err != nil {
					return err
				}
			}
			coverMode := workCoverPropagateMode(&workB)
			if err := propagateWork(ctx, q, &workB, "", "", now, coverMode); err != nil {
				return err
			}
			if s.autoScrape && hasEmptyUnlockedFields(&workB) {
				if err := q.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
					WorkID:      workB.ID,
					NextRunAt:   now,
					UpdatedAt:   now,
					StaleBefore: now - scrapeJobLeaseMs,
				}); err != nil {
					return err
				}
				queuedScrape = true
			}
			syncTargets := []string{workB.ID}
			if len(survivingA) > 0 {
				syncTargets = append(syncTargets, workA.ID)
			}
			for _, uid := range affectedUsers {
				if err := SyncWorkStatesTx(ctx, q, uid, syncTargets, now); err != nil {
					return err
				}
			}
			return nil
		})
		cleanupSplitCover := func() {
			if staged != nil {
				staged.abort()
			} else if preSplitCover != nil && preSplitCover.createdKey != "" {
				s.deleteBlobBestEffort(preSplitCover.createdKey)
			}
		}
		if errors.Is(err, errRetryLock) {
			cleanupSplitCover()
			unlock()
			continue
		}
		if err != nil {
			cleanupSplitCover()
			unlock()
			return model.Book{}, err
		}
		if err := staged.commit(); err != nil {
			unlock()
			return model.Book{}, err
		}
		if oldWorkACoverKey != "" {
			s.deleteBlobBestEffort(oldWorkACoverKey)
			s.evictCoverCache(oldWorkACoverKey, oldWorkACoverHash)
		}
		unlock()
		if queuedScrape {
			s.WakeScrape()
		}
		return s.GetByHash(ctx, userID, hash)
	}
}

// ReadestCanOpen reports whether Readest reads the format. CBR is the only library format it cannot open
// (no RAR support in foliate-js), so CBR books stay out of Readest libraries and have no per-user `books` row;
// KOReader and other OPDS readers get them from the catalog (docs/adr/0012-cbr-outside-readest.md).
func ReadestCanOpen(format string) bool { return format != string(CBR) }

func marshalJSON(v any) string {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(sb.String(), "\n")
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}
