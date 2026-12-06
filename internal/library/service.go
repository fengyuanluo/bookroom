// Package library owns the shared book collection: ingesting files, their metadata, covers, and per-user
// shelf/status state materialized into Readest `books` rows on demand (ADR 0014).
package library

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// Service is the library. All file paths are below DataDir.
type Service struct {
	st         *store.Store
	libDir     string
	coverDir   string
	tmpDir     string
	maxUpload  int64
	autoScrape bool

	locks [1024]sync.Mutex // hash-sharded locks serializing concurrent ingests/edits of the same book

	// OnScrapeQueued is called after an ingest queued a scrape job (the scraper's wake-up).
	OnScrapeQueued func()
}

// New prepares the directory layout under dataDir.
func New(st *store.Store, dataDir string, maxUpload int64, autoScrape bool) (*Service, error) {
	s := &Service{
		st: st, libDir: filepath.Join(dataDir, "library"), coverDir: filepath.Join(dataDir, "covers"),
		tmpDir: filepath.Join(dataDir, "tmp"), maxUpload: maxUpload, autoScrape: autoScrape,
	}
	for _, d := range []string{s.libDir, s.coverDir, s.tmpDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// TmpDir is where streamed uploads are spooled before they are hashed.
func (s *Service) TmpDir() string { return s.tmpDir }

// MaxUpload is the configured maximum upload size in bytes.
func (s *Service) MaxUpload() int64 { return s.maxUpload }

// AutoScrape reports whether background metadata scraping is enabled.
func (s *Service) AutoScrape() bool { return s.autoScrape }

func (s *Service) lock(hash string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(hash))
	mu := &s.locks[h.Sum32()%uint32(len(s.locks))]
	mu.Lock()
	return mu.Unlock
}

// IngestOptions tunes one ingest.
type IngestOptions struct {
	AddedBy    string // user id of the uploader; "" for server-side imports
	Shelf      string // shelf to put the book on for AddedBy
	ExpectHash string // when set, the file must hash to this value (Readest storage uploads)
	// SkipProjection names a user whose Readest client pushes its own books row for this file, so the server
	// must not race it with a projected row.
	SkipProjection string
	// SeedMetadata provides external metadata (e.g. from a search source). On a newly created book,
	// non-empty fields take precedence over embedded/filename parsing; on an existing book, only empty
	// unlocked fields are filled.
	SeedMetadata *Metadata
	// SeedCover and SeedCoverExt provide an external cover image used when the file has no embedded cover
	// (or when filling an existing coverless book if cover is unlocked).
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
func (s *Service) IngestReader(ctx context.Context, r io.Reader, name string, opts IngestOptions) (api.Book, bool, error) {
	if _, ok := FormatOf(name); !ok {
		return api.Book{}, false, apperr.Unsupported("unsupported file type: " + filepath.Ext(name))
	}
	tmp, err := s.Spool(r)
	if err != nil {
		return api.Book{}, false, err
	}
	defer os.Remove(tmp) // no-op after a successful rename into the library
	return s.ingest(ctx, tmp, true, name, opts)
}

// IngestSpooledFile ingests an already-spooled temporary file (taking ownership and deleting it if unused).
func (s *Service) IngestSpooledFile(ctx context.Context, tmpPath, name string, opts IngestOptions) (api.Book, bool, error) {
	defer os.Remove(tmpPath)
	if _, ok := FormatOf(name); !ok {
		return api.Book{}, false, apperr.Unsupported("unsupported file type: " + filepath.Ext(name))
	}
	return s.ingest(ctx, tmpPath, true, name, opts)
}

// Spool copies r into a temporary file, enforcing the upload limit.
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

// IngestFile imports a file that stays where it is: it is hard-linked into the library when possible and
// copied otherwise.
func (s *Service) IngestFile(ctx context.Context, path string, opts IngestOptions) (api.Book, bool, error) {
	if _, ok := FormatOf(path); !ok {
		return api.Book{}, false, apperr.Unsupported("unsupported file type: " + filepath.Ext(path))
	}
	return s.ingest(ctx, path, false, filepath.Base(path), opts)
}

func (s *Service) ingest(ctx context.Context, src string, owned bool, name string, opts IngestOptions) (api.Book, bool, error) {
	format, ok := FormatOf(name)
	if !ok {
		return api.Book{}, false, apperr.Unsupported("unsupported file type: " + filepath.Ext(name))
	}
	hash, size, err := PartialMD5File(src)
	if err != nil {
		return api.Book{}, false, err
	}
	if size == 0 {
		return api.Book{}, false, apperr.BadRequest("empty file")
	}
	if opts.ExpectHash != "" && opts.ExpectHash != hash {
		return api.Book{}, false, apperr.BadRequest("file content does not match bookHash")
	}
	unlock := s.lock(hash)
	defer unlock()

	if existingLB, err := s.st.Q.GetLibraryBook(ctx, hash); err == nil {
		if err := s.fillFromSeed(ctx, hash, opts.SeedMetadata, opts.SeedCover, opts.SeedCoverExt); err != nil {
			return api.Book{}, false, err
		}
		if opts.AddedBy != "" && opts.Shelf != "" && ReadestCanOpen(string(format)) {
			now := time.Now().UnixMilli()
			if err := s.st.Tx(ctx, func(q *db.Queries) error {
				return ensureUserBookTx(ctx, q, &existingLB, opts.AddedBy, opts.Shelf, "", now)
			}); err != nil {
				return api.Book{}, false, err
			}
		}
		b, err := s.Get(ctx, opts.AddedBy, hash)
		return b, false, err
	} else if !store.IsNotFound(err) {
		return api.Book{}, false, err
	}

	if err := ValidateBookFile(src, format); err != nil {
		return api.Book{}, false, err
	}

	m := Parse(ctx, src, format, name)
	now := time.Now().UnixMilli()
	lb := db.LibraryBook{
		Hash: hash, Format: string(format), Size: size, FileName: hash + "." + format.Ext(),
		OriginalFilename: name, FilenameMd5: md5Hex(name), Title: m.Title, Authors: encodeList(m.Authors),
		Series: m.Series, SeriesIndex: m.SeriesIndex, Description: m.Description, Publisher: m.Publisher,
		Published: m.Published, Language: m.Language, Isbn: m.ISBN, Tags: encodeList(m.Tags),
		WorkType: string(api.WorkTypeUnknown), LockedFields: "[]", CreatedAt: now, UpdatedAt: now,
	}
	applySeedToNewBook(&lb, opts.SeedMetadata)
	if lb.Title == "" {
		lb.Title = strings.TrimSuffix(name, filepath.Ext(name))
	}
	if m.PageCount != nil {
		lb.PageCount = new(int64(*m.PageCount))
	}
	if lb.Isbn != "" && (lb.WorkType == "" || lb.WorkType == string(api.WorkTypeUnknown)) {
		lb.WorkType = string(api.WorkTypePublished)
	}
	if opts.AddedBy != "" {
		lb.AddedBy = new(opts.AddedBy)
	}

	dest := s.bookPath(&lb)
	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return api.Book{}, false, err
	}
	if err := placeFile(src, dest, owned); err != nil {
		os.RemoveAll(filepath.Dir(dest))
		return api.Book{}, false, err
	}
	coverData, coverExt := m.Cover, m.CoverExt
	if len(coverData) == 0 || coverExt == "" {
		coverData, coverExt = opts.SeedCover, opts.SeedCoverExt
	}
	if len(coverData) > 0 && coverExt != "" {
		if err := s.writeCover(&lb, coverData, coverExt); err != nil {
			os.RemoveAll(filepath.Dir(dest))
			return api.Book{}, false, err
		}
	}

	err = s.st.Tx(ctx, func(q *db.Queries) error {
		if err := q.InsertLibraryBook(ctx, insertParams(&lb)); err != nil {
			return err
		}
		if opts.AddedBy != "" && opts.Shelf != "" && opts.AddedBy != opts.SkipProjection && ReadestCanOpen(lb.Format) {
			if err := ensureUserBookTx(ctx, q, &lb, opts.AddedBy, opts.Shelf, "", now); err != nil {
				return err
			}
		}
		if s.autoScrape {
			return q.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{Hash: hash, NextRunAt: now, UpdatedAt: now})
		}
		return nil
	})
	if err != nil {
		os.RemoveAll(filepath.Dir(dest))
		if lb.CoverFile != "" {
			os.Remove(s.coverPath(&lb))
		}
		return api.Book{}, false, err
	}
	if !opts.DeferScrapeWake {
		s.WakeScrape()
	}
	b, err := s.Get(ctx, opts.AddedBy, hash)
	return b, true, err
}

// applySeedToNewBook overlays non-empty external metadata onto a newly ingested book so external
// structured metadata (especially for TXT without embedded tags) is not overwritten by filename parsing.
func applySeedToNewBook(lb *db.LibraryBook, seed *Metadata) {
	if seed == nil {
		return
	}
	if t := strings.TrimSpace(seed.Title); t != "" {
		lb.Title = t
	}
	if authors := cleanList(seed.Authors); len(authors) > 0 {
		lb.Authors = encodeList(authors)
	}
	if ser := strings.TrimSpace(seed.Series); ser != "" {
		lb.Series = ser
	}
	if seed.SeriesIndex != nil {
		lb.SeriesIndex = seed.SeriesIndex
	}
	if d := strings.TrimSpace(seed.Description); d != "" {
		lb.Description = d
	}
	if pub := strings.TrimSpace(seed.Publisher); pub != "" {
		lb.Publisher = pub
	}
	if pubd := strings.TrimSpace(seed.Published); pubd != "" {
		lb.Published = pubd
	}
	if lang := strings.TrimSpace(seed.Language); lang != "" {
		lb.Language = lang
	}
	if isbn, ok := NormalizeISBN(seed.ISBN); ok {
		lb.Isbn = isbn
	}
	if tags := cleanList(seed.Tags); len(tags) > 0 {
		lb.Tags = encodeList(tags)
	}
	if seed.WorkType != "" && seed.WorkType != api.WorkTypeUnknown {
		lb.WorkType = string(seed.WorkType)
	}
	if seed.Webnovel != nil {
		if lb.WorkType == "" || lb.WorkType == string(api.WorkTypeUnknown) {
			lb.WorkType = string(api.WorkTypeWebnovel)
		}
		if lb.WorkType == string(api.WorkTypeWebnovel) {
			b, _ := json.Marshal(seed.Webnovel)
			lb.Webnovel = new(string(b))
		}
	}
}

// placeFile moves (owned) or links/copies src to dest.
func placeFile(src, dest string, owned bool) error {
	if owned {
		if err := os.Rename(src, dest); err == nil {
			return nil
		}
	} else if err := os.Link(src, dest); err == nil {
		return nil
	}
	return copyFile(src, dest)
}

func copyFile(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dest + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func insertParams(lb *db.LibraryBook) db.InsertLibraryBookParams {
	return db.InsertLibraryBookParams{
		Hash: lb.Hash, Format: lb.Format, Size: lb.Size, FileName: lb.FileName, OriginalFilename: lb.OriginalFilename,
		FilenameMd5: lb.FilenameMd5, Title: lb.Title, Authors: lb.Authors, Series: lb.Series, SeriesIndex: lb.SeriesIndex,
		Description: lb.Description, Publisher: lb.Publisher, Published: lb.Published, Language: lb.Language,
		Isbn: lb.Isbn, Tags: lb.Tags, PageCount: lb.PageCount, WorkType: lb.WorkType, Webnovel: lb.Webnovel,
		CoverFile: lb.CoverFile, CoverHash: lb.CoverHash, LockedFields: lb.LockedFields,
		MetadataSource: lb.MetadataSource, AddedBy: lb.AddedBy, CreatedAt: lb.CreatedAt, UpdatedAt: lb.UpdatedAt,
	}
}

func (s *Service) bookPath(lb *db.LibraryBook) string {
	return filepath.Join(s.libDir, lb.Hash[:2], lb.Hash, lb.FileName)
}

func (s *Service) coverPath(lb *db.LibraryBook) string {
	return filepath.Join(s.coverDir, lb.Hash[:2], lb.CoverFile)
}

type stagedCover struct {
	created string
	old     string
}

func (c *stagedCover) commit() error {
	if c == nil {
		return nil
	}
	if c.old != "" && c.old != c.created {
		os.Remove(c.old)
	}
	return nil
}

func (c *stagedCover) abort() {
	if c != nil && c.created != "" {
		os.Remove(c.created)
	}
}

// stageCover atomically writes cover bytes to a content-addressed path before the DB transaction commits
// and updates lb's cover fields; on Tx rollback abort removes only the newly created file, while on Tx
// commit any superseded old cover file is cleaned up.
func (s *Service) stageCover(lb *db.LibraryBook, data []byte, ext string) (*stagedCover, error) {
	sum := sha256.Sum256(data)
	coverHash := hex.EncodeToString(sum[:8])
	name := lb.Hash + "-" + coverHash + "." + ext
	p := filepath.Join(s.coverDir, lb.Hash[:2], name)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return nil, err
	}
	tmp := p + ".part"
	if err := os.WriteFile(tmp, data, 0o640); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	oldPath := ""
	if lb.CoverFile != "" && lb.CoverFile != name {
		oldPath = s.coverPath(lb)
	}
	created := ""
	if lb.CoverFile != name {
		created = p
	}
	lb.CoverFile, lb.CoverHash = name, coverHash
	return &stagedCover{created: created, old: oldPath}, nil
}

// writeCover stores cover bytes immediately (used during fresh ingest before the row exists) and updates lb's cover fields.
func (s *Service) writeCover(lb *db.LibraryBook, data []byte, ext string) error {
	st, err := s.stageCover(lb, data, ext)
	if err != nil {
		return err
	}
	return st.commit()
}

// File locates a book file for download.
type File struct {
	Path     string
	Name     string // download file name
	MIME     string
	Size     int64
	Modified time.Time
}

// BookFile returns the stored file of a book.
func (s *Service) BookFile(ctx context.Context, hash string) (File, error) {
	lb, err := s.row(ctx, hash)
	if err != nil {
		return File{}, err
	}
	name := lb.OriginalFilename
	if name == "" {
		name = lb.FileName
	}
	return File{Path: s.bookPath(&lb), Name: name, MIME: Format(lb.Format).MIME(), Size: lb.Size,
		Modified: time.UnixMilli(lb.CreatedAt)}, nil
}

// coverMIME maps a cover file name to its image MIME type.
func coverMIME(coverFile string) string {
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

// CoverFile returns the stored cover of a book.
func (s *Service) CoverFile(ctx context.Context, hash string) (File, string, error) {
	lb, err := s.row(ctx, hash)
	if err != nil {
		return File{}, "", err
	}
	if lb.CoverFile == "" {
		return File{}, "", apperr.NotFound("book has no cover")
	}
	ext := strings.TrimPrefix(filepath.Ext(lb.CoverFile), ".")
	return File{Path: s.coverPath(&lb), Name: "cover." + ext, MIME: coverMIME(lb.CoverFile), Modified: time.UnixMilli(lb.UpdatedAt)}, lb.CoverHash, nil
}

// CoverMIMEs resolves cover image MIME types for a batch of book hashes (used by OPDS feeds).
func (s *Service) CoverMIMEs(ctx context.Context, hashes []string) (map[string]string, error) {
	out := make(map[string]string, len(hashes))
	const batch = 500
	for start := 0; start < len(hashes); start += batch {
		rows, err := s.st.Q.GetLibraryBooksByHashes(ctx, hashes[start:min(start+batch, len(hashes))])
		if err != nil {
			return nil, err
		}
		for _, lb := range rows {
			if lb.CoverFile != "" {
				out[lb.Hash] = coverMIME(lb.CoverFile)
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

func (s *Service) row(ctx context.Context, hash string) (db.LibraryBook, error) {
	lb, err := s.st.Q.GetLibraryBook(ctx, hash)
	if store.IsNotFound(err) {
		return lb, apperr.NotFound("no such book")
	}
	return lb, err
}

// Delete removes a book from the library and tombstones it in every user's Readest library.
func (s *Service) Delete(ctx context.Context, hash string) error {
	unlock := s.lock(hash)
	defer unlock()
	lb, err := s.row(ctx, hash)
	if err != nil {
		return err
	}
	err = s.st.Tx(ctx, func(q *db.Queries) error {
		if _, err := q.DeleteLibraryBook(ctx, hash); err != nil {
			return err
		}
		return q.TombstoneLibraryBook(ctx, db.TombstoneLibraryBookParams{Now: new(time.Now().UnixMilli()), BookHash: hash})
	})
	if err != nil {
		return err
	}
	os.RemoveAll(filepath.Dir(s.bookPath(&lb)))
	if lb.CoverFile != "" {
		os.Remove(s.coverPath(&lb))
	}
	return nil
}

// SetCoverIfMissing adopts a cover image (e.g. the one a Readest client rendered for a PDF) when the book
// has none. It reports whether the cover was taken.
func (s *Service) SetCoverIfMissing(ctx context.Context, hash string, data []byte) (bool, error) {
	ext := SniffImage(data)
	if ext == "" || len(data) > maxCoverBytes {
		return false, nil
	}
	unlock := s.lock(hash)
	defer unlock()
	written, err := s.saveMetadata(ctx, hash, &Metadata{Cover: data, CoverExt: ext}, []api.MetadataField{api.MetadataFieldCover}, applyFillIfEmpty, "")
	if err != nil {
		return false, err
	}
	return len(written) > 0, nil
}

// ReadestCanOpen reports whether Readest reads the format. CBR is the only library format it cannot open
// (no RAR support in foliate-js), so CBR books stay out of Readest libraries and have no per-user state;
// KOReader and other OPDS readers get them from the catalog (docs/adr/0012-cbr-outside-readest.md).
func ReadestCanOpen(format string) bool { return format != string(CBR) }

// BookRow builds the authoritative Readest `books` row for a library book materialized into a user's
// personal shelves or reading list (ADR 0014): marked uploaded so Readest offers on-demand download, with
// library metadata and cover clocks aligned to library_books.updated_at.
func BookRow(lb *db.LibraryBook, userID string, now int64) db.Book {
	b := db.Book{
		UserID: userID, BookHash: lb.Hash, Format: lb.Format, Title: lb.Title,
		OriginalFilename: new(lb.OriginalFilename), Author: strings.Join(decodeList(lb.Authors), ", "),
		Tags: new(lb.Tags), PageCount: lb.PageCount, Metadata: new(readestMetadata(lb)),
		MetadataUpdatedAt: new(lb.UpdatedAt), CreatedAt: new(lb.CreatedAt), UpdatedAt: new(lb.CreatedAt),
		UploadedAt: new(lb.CreatedAt), SyncedAt: now,
	}
	if lb.CoverHash != "" {
		b.CoverHash, b.CoverUpdatedAt = new(lb.CoverHash), new(lb.UpdatedAt)
	}
	return b
}

// projection is the InsertBookIfAbsentParams form of BookRow.
func projection(lb *db.LibraryBook, now int64) db.InsertBookIfAbsentParams {
	b := BookRow(lb, "", now)
	return db.InsertBookIfAbsentParams{
		BookHash: b.BookHash, Format: b.Format, Title: b.Title, OriginalFilename: b.OriginalFilename,
		Author: b.Author, Tags: b.Tags, CoverHash: b.CoverHash, CoverUpdatedAt: b.CoverUpdatedAt,
		PageCount: b.PageCount, Metadata: b.Metadata, MetadataUpdatedAt: b.MetadataUpdatedAt,
		CreatedAt: b.CreatedAt, UpdatedAt: b.UpdatedAt, UploadedAt: b.UploadedAt, SyncedAt: b.SyncedAt,
	}
}

// readestMetadata renders the library fields as Readest's BookMetadata JSON.
func readestMetadata(lb *db.LibraryBook) string {
	m := map[string]any{"title": lb.Title, "author": strings.Join(decodeList(lb.Authors), ", "), "language": lb.Language}
	put := func(k, v string) {
		if v != "" {
			m[k] = v
		}
	}
	put("publisher", lb.Publisher)
	put("published", lb.Published)
	put("description", lb.Description)
	put("isbn", lb.Isbn)
	put("identifier", lb.Isbn)
	put("series", lb.Series)
	if lb.SeriesIndex != nil && lb.Series != "" {
		m["seriesIndex"] = *lb.SeriesIndex
	}
	if tags := decodeList(lb.Tags); len(tags) > 0 {
		m["subject"] = tags
	}
	return marshalJSON(m)
}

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
