package serial

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"bookroom/internal/apperr"
	"bookroom/internal/blobstore"
	"bookroom/internal/legado"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/packager"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// AudioBookHash deterministically derives the 32-char lowercase hex MD5 bookHash
// for a virtual LEGADOAUDIO audiobook work projected into Readest `books`.
func AudioBookHash(workID string) string {
	sum := md5.Sum([]byte("bookroom-audio:" + workID))
	return hex.EncodeToString(sum[:])
}

// AudioStableIdentifier returns the fixed identifier used for Readest meta_hash invariance.
func AudioStableIdentifier(workID string) string {
	return "urn:bookroom:audio:" + workID
}

// AudioIngestInput configures an instant shelf projection for a Legado audio book (bookSourceType=1).
type AudioIngestInput struct {
	UserID       string
	Shelf        string
	SourceID     string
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
	Chapters     []legado.Chapter
}

// AudioIngestResult summarizes the shelved or reused audiobook work.
type AudioIngestResult struct {
	WorkID       string `json:"workId"`
	BookHash     string `json:"bookHash"`
	MetaHash     string `json:"metaHash"`
	Format       string `json:"format"`
	Title        string `json:"title"`
	Author       string `json:"author"`
	ChapterCount int    `json:"chapterCount"`
	Reused       bool   `json:"reused"`
}

// AudioManifestChapter describes one chapter inside an audiobook manifest.
type AudioManifestChapter struct {
	Index      int    `json:"index"`
	Title      string `json:"title"`
	ChapterURL string `json:"chapterUrl"`
}

// AudioWorkManifest holds the complete playback manifest for an audiobook work.
type AudioWorkManifest struct {
	WorkID        string                 `json:"workId"`
	BookHash      string                 `json:"bookHash"`
	Title         string                 `json:"title"`
	Author        string                 `json:"author"`
	Intro         string                 `json:"intro"`
	CoverHash     string                 `json:"coverHash"`
	SourceID      string                 `json:"sourceId"`
	SourceName    string                 `json:"sourceName"`
	BookURL       string                 `json:"bookUrl"`
	TocURL        string                 `json:"tocUrl"`
	TotalChapters int                    `json:"totalChapters"`
	LastCheckedAt int64                  `json:"lastCheckedAt"`
	LastUpdatedAt int64                  `json:"lastUpdatedAt"`
	Chapters      []AudioManifestChapter `json:"chapters"`
}

// AudioChapterRow identifies one audiobook chapter record for playback resolution.
type AudioChapterRow struct {
	WorkID     string
	SourceID   string
	BookURL    string
	Index      int
	Title      string
	ChapterURL string
}

// AudioTOCUpdateResult reports the outcome of refreshing an audiobook work's TOC.
type AudioTOCUpdateResult struct {
	WorkID      string
	BookHash    string
	MetaHash    string
	Updated     bool
	OldChapters int
	NewChapters int
}

func audioChapterURLHash(chapterURL string) string {
	sum := sha256.Sum256([]byte(chapterURL))
	return hex.EncodeToString(sum[:])
}

func insertAudioChaptersTx(ctx context.Context, tx *sql.Tx, workID string, chapters []legado.Chapter) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM serial_chapters WHERE work_id = ?`, workID); err != nil {
		return fmt.Errorf("serial: clear audiobook chapters: %w", err)
	}
	if len(chapters) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO serial_chapters (work_id, chapter_idx, title, chapter_url, clean_xhtml, content_hash)
VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, ch := range chapters {
		if _, err := stmt.ExecContext(ctx, workID, i, ch.Title, ch.URL, []byte{}, audioChapterURLHash(ch.URL)); err != nil {
			return fmt.Errorf("serial: insert audiobook chapter %d: %w", i, err)
		}
	}
	return nil
}

func audioReadestWorkMeta(w *db.Work, sourceID string, chapterCount int) string {
	var authors, tags []string
	_ = json.Unmarshal([]byte(w.Authors), &authors)
	_ = json.Unmarshal([]byte(w.Tags), &tags)
	m := map[string]any{
		"title":        w.Title,
		"author":       strings.Join(authors, ", "),
		"description":  w.Description,
		"publisher":    w.Publisher,
		"published":    w.Published,
		"language":     w.Language,
		"isbn":         w.Isbn,
		"tags":         tags,
		"workId":       w.ID,
		"filePath":     "bookroom-audio://" + w.ID,
		"sourceId":     sourceID,
		"chapterCount": chapterCount,
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func upsertAudiobookUserRowsTx(ctx context.Context, tx *sql.Tx, userID, shelf string, w *db.Work, bookHash, metaHash, sourceID string, chapterCount int, now int64) error {
	if userID == "" {
		return nil
	}
	shelfNorm := store.NormalizeShelf(shelf)
	var groupID, groupName, groupUpdatedAt any
	if shelfNorm != "" {
		gsum := md5.Sum([]byte(shelfNorm))
		groupID = hex.EncodeToString(gsum[:])[:7]
		groupName = shelfNorm
		groupUpdatedAt = now
	}
	var authors []string
	_ = json.Unmarshal([]byte(w.Authors), &authors)
	authorStr := strings.Join(authors, ", ")
	var covHash, covAt any
	if w.CoverHash != "" {
		covHash = w.CoverHash
		covAt = now
	}
	virtualPath := "bookroom-audio://" + w.ID
	if _, err := tx.ExecContext(ctx, `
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
  synced_at = MAX(excluded.synced_at, books.synced_at + 1),
  deleted_at = NULL`,
		userID, bookHash, metaHash, string(model.BookFormatLEGADOAUDIO), w.Title, virtualPath, authorStr,
		w.Tags, covHash, covAt, audioReadestWorkMeta(w, sourceID, chapterCount), now,
		groupID, groupName, groupUpdatedAt, now, now, now); err != nil {
		return fmt.Errorf("serial: upsert audiobook user book: %w", err)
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
		userID, w.ID, shelfNorm, groupUpdatedAtValue(shelfNorm, now), now); err != nil {
		return fmt.Errorf("serial: upsert audiobook user work state: %w", err)
	}
	return nil
}

func validateAudioChapters(chapters []legado.Chapter) error {
	if len(chapters) == 0 {
		return errors.New("serial: at least one audio chapter is required")
	}
	if len(chapters) > MaxChapters {
		return apperr.TooLarge("serial: chapter count exceeds limit")
	}
	for _, ch := range chapters {
		if len(ch.Title) > maxChapterTitleBytes || len(ch.URL) > maxChapterURLBytes {
			return apperr.TooLarge("serial: audio chapter title or URL exceeds limit")
		}
		if strings.TrimSpace(ch.URL) == "" {
			return apperr.BadRequest("serial: audio chapter URL must not be empty")
		}
	}
	return nil
}

// IngestAudiobook shelves a Legado audio book (bookSourceType=1) without downloading audio
// files, creating an EPUB, or inserting a library_books row.
func (s *Service) IngestAudiobook(ctx context.Context, in AudioIngestInput) (AudioIngestResult, error) {
	if strings.TrimSpace(in.Title) == "" {
		return AudioIngestResult{}, errors.New("serial: title is required")
	}
	if strings.TrimSpace(in.SourceID) == "" || strings.TrimSpace(in.BookURL) == "" {
		return AudioIngestResult{}, errors.New("serial: sourceId and bookUrl are required")
	}
	if err := validateAudioChapters(in.Chapters); err != nil {
		return AudioIngestResult{}, err
	}
	if len(in.CoverBytes) > packager.MaxCoverBytes {
		return AudioIngestResult{}, apperr.TooLarge("serial: cover exceeds limit")
	}

	// Serialize concurrent ingests of the same (source_id, book_url) BEFORE checking existence
	// so concurrent callers never create duplicate audiobook works.
	unlockSource := s.workLocks.lock("audio:" + in.SourceID + "\x00" + in.BookURL)
	defer unlockSource()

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
	isbnNorm := ""
	if norm, ok := library.NormalizeISBN(in.ISBN); ok {
		isbnNorm = norm
	}
	seedSrc := strings.TrimSpace(in.SeedSource)
	if seedSrc == "" {
		seedSrc = "discover:" + in.SourceID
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
	setDefaultFS(model.MetadataFieldWorkType, true)

	// Check if an audiobook work for this (source_id, book_url) already exists.
	var existingWorkID string
	err := s.st.R.QueryRowContext(ctx, `
SELECT s.work_id
FROM serial_sources s
JOIN works w ON w.id = s.work_id
WHERE s.source_id = ? AND s.book_url = ? AND w.work_type = ?
LIMIT 1`, in.SourceID, in.BookURL, string(model.WorkTypeAudiobook)).Scan(&existingWorkID)
	reused := false
	workID := existingWorkID
	if errors.Is(err, sql.ErrNoRows) {
		workIDSum := md5.Sum([]byte(uuid.NewString()))
		workID = "wk_" + hex.EncodeToString(workIDSum[:])
	} else if err != nil {
		return AudioIngestResult{}, err
	} else {
		reused = true
	}

	unlock := s.workLocks.lock(workID)
	defer unlock()

	coverFile, coverHash, createdCover, err := s.prepareCoverFileCtx(ctx, workID, in.CoverBytes, in.CoverMIME)
	if err != nil {
		return AudioIngestResult{}, err
	}
	cleanupCover := func() {
		if createdCover && coverFile != "" {
			s.deleteBlobBestEffort(blobstore.CoverKey(coverFile))
		}
	}
	if coverFile != "" {
		setDefaultFS(model.MetadataFieldCover, true)
	}

	now := time.Now().UnixMilli()
	bookHash := AudioBookHash(workID)
	metaHash := ComputeMetaHash(in.Title, displayAuthor, AudioStableIdentifier(workID))
	tocURL := strings.TrimSpace(in.TocURL)
	if tocURL == "" {
		tocURL = in.BookURL
	}

	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		cleanupCover()
		return AudioIngestResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			cleanupCover()
		}
	}()

	var projWork db.Work
	var propagateReuse bool
	var adoptedCoverReuse bool
	var postCommitDeleteCoverKey string
	if reused {
		qTx := db.New(tx)
		wRow, werr := qTx.GetWork(ctx, workID)
		if werr != nil {
			return AudioIngestResult{}, fmt.Errorf("serial: load reused audiobook: %w", werr)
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
			WorkType:    model.WorkTypeAudiobook,
			Webnovel:    in.Webnovel,
		}
		changed, adoptedCover, wnChanged := mergeSerialWorkRow(&wRow, incomingMeta, coverFile, coverHash, seedSrc, fsMap)
		if createdCover && !adoptedCover && coverFile != "" && wRow.CoverFile != coverFile {
			// Defer unused cover deletion until strictly after tx.Commit() so we never hold
			// the SQLite write lock across S3 network I/O; rollback still removes via cleanupCover().
			// Never delete when wRow.CoverFile == coverFile (healing a previously missing cover blob).
			postCommitDeleteCoverKey = blobstore.CoverKey(coverFile)
		}
		if changed || wnChanged {
			propagateReuse = true
			adoptedCoverReuse = adoptedCover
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
				return AudioIngestResult{}, fmt.Errorf("serial: update reused audiobook work: %w", err)
			}
		}
		projWork = wRow
		var wAuthors []string
		_ = json.Unmarshal([]byte(wRow.Authors), &wAuthors)
		metaHash = ComputeMetaHash(wRow.Title, strings.Join(wAuthors, ", "), AudioStableIdentifier(workID))
	} else {
		authorsJSONBytes, _ := json.Marshal(cleanAuthors)
		authorsJSON := string(authorsJSONBytes)
		tagsJSONBytes, _ := json.Marshal(cleanTags)
		tagsJSON := string(tagsJSONBytes)
		var webnovelPtr *string
		if in.Webnovel != nil {
			wb, _ := json.Marshal(in.Webnovel)
			webnovelPtr = new(string(wb))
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
			WorkType:       string(model.WorkTypeAudiobook),
			Webnovel:       webnovelPtr,
			CoverFile:      coverFile,
			CoverHash:      coverHash,
			LockedFields:   "[]",
			MetadataSource: seedSrc,
			FieldSources:   library.EncodeFieldSources(fsMap),
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO works (
  id, primary_hash, title, authors, norm_title, norm_author, description,
  publisher, published, language, isbn, tags, work_type, webnovel,
  metadata_source, field_sources, cover_file, cover_hash, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			projWork.ID, projWork.PrimaryHash, projWork.Title, projWork.Authors, projWork.NormTitle, projWork.NormAuthor, projWork.Description,
			projWork.Publisher, projWork.Published, projWork.Language, projWork.Isbn, projWork.Tags, projWork.WorkType, projWork.Webnovel,
			projWork.MetadataSource, projWork.FieldSources, projWork.CoverFile, projWork.CoverHash, now, now); err != nil {
			return AudioIngestResult{}, fmt.Errorf("serial: insert audiobook work: %w", err)
		}
	}

	var prevChCount int
	if reused {
		_ = tx.QueryRowContext(ctx, `SELECT chapter_count FROM serial_sources WHERE work_id = ?`, workID).Scan(&prevChCount)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO serial_sources (work_id, source_id, book_url, toc_url, chapter_count, last_checked_at, last_updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(work_id) DO UPDATE SET
  source_id = excluded.source_id,
  book_url = excluded.book_url,
  toc_url = excluded.toc_url,
  chapter_count = excluded.chapter_count,
  last_checked_at = excluded.last_checked_at,
  last_updated_at = excluded.last_updated_at`,
		workID, in.SourceID, in.BookURL, tocURL, len(in.Chapters), now, now); err != nil {
		return AudioIngestResult{}, fmt.Errorf("serial: upsert audiobook serial_sources: %w", err)
	}
	if err := insertAudioChaptersTx(ctx, tx, workID, in.Chapters); err != nil {
		return AudioIngestResult{}, err
	}
	if reused && (propagateReuse || prevChCount != len(in.Chapters)) {
		var wAuthors []string
		_ = json.Unmarshal([]byte(projWork.Authors), &wAuthors)
		var covHash, covAt any
		if adoptedCoverReuse && projWork.CoverHash != "" {
			covHash = projWork.CoverHash
			covAt = now
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE books SET
  title = ?,
  author = ?,
  tags = ?,
  metadata = ?,
  metadata_updated_at = ?,
  cover_hash = COALESCE(?, cover_hash),
  cover_updated_at = COALESCE(?, cover_updated_at),
  updated_at = ?,
  synced_at = MAX(?, books.synced_at + 1)
WHERE book_hash = ? AND deleted_at IS NULL`,
			projWork.Title, strings.Join(wAuthors, ", "), projWork.Tags,
			audioReadestWorkMeta(&projWork, in.SourceID, len(in.Chapters)), now,
			covHash, covAt, now, now, bookHash); err != nil {
			return AudioIngestResult{}, fmt.Errorf("serial: propagate reused audiobook: %w", err)
		}
	}
	if err := upsertAudiobookUserRowsTx(ctx, tx, in.UserID, in.Shelf, &projWork, bookHash, metaHash, in.SourceID, len(in.Chapters), now); err != nil {
		return AudioIngestResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return AudioIngestResult{}, err
	}
	committed = true
	if postCommitDeleteCoverKey != "" {
		s.deleteBlobBestEffort(postCommitDeleteCoverKey)
	}

	var outAuthors []string
	_ = json.Unmarshal([]byte(projWork.Authors), &outAuthors)
	return AudioIngestResult{
		WorkID:       workID,
		BookHash:     bookHash,
		MetaHash:     metaHash,
		Format:       string(model.BookFormatLEGADOAUDIO),
		Title:        projWork.Title,
		Author:       strings.Join(outAuthors, ", "),
		ChapterCount: len(in.Chapters),
		Reused:       reused,
	}, nil
}

// GetAudiobookManifest loads the full chapter manifest for an audiobook work.
func (s *Service) GetAudiobookManifest(ctx context.Context, workID string) (AudioWorkManifest, error) {
	var (
		m           AudioWorkManifest
		authorsJSON string
		workType    string
		primaryHash string
	)
	err := s.st.R.QueryRowContext(ctx, `
SELECT w.id, w.primary_hash, w.work_type, w.title, w.authors, w.description, COALESCE(w.cover_hash, ''),
       ss.source_id, COALESCE(ls.book_source_name, ''), ss.book_url, ss.toc_url,
       ss.chapter_count, ss.last_checked_at, ss.last_updated_at
FROM works w
JOIN serial_sources ss ON ss.work_id = w.id
LEFT JOIN legado_sources ls ON ls.source_id = ss.source_id
WHERE w.id = ?`, workID).Scan(
		&m.WorkID, &primaryHash, &workType, &m.Title, &authorsJSON, &m.Intro, &m.CoverHash,
		&m.SourceID, &m.SourceName, &m.BookURL, &m.TocURL,
		&m.TotalChapters, &m.LastCheckedAt, &m.LastUpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AudioWorkManifest{}, apperr.NotFound("audiobook work not found")
	}
	if err != nil {
		return AudioWorkManifest{}, err
	}
	if workType != string(model.WorkTypeAudiobook) {
		return AudioWorkManifest{}, apperr.NotFound("work is not an audiobook")
	}
	if primaryHash != "" {
		m.BookHash = primaryHash
	} else {
		m.BookHash = AudioBookHash(m.WorkID)
	}
	var authors []string
	_ = json.Unmarshal([]byte(authorsJSON), &authors)
	m.Author = strings.Join(authors, ", ")

	rows, err := s.st.R.QueryContext(ctx, `
SELECT chapter_idx, title, chapter_url
FROM serial_chapters
WHERE work_id = ?
ORDER BY chapter_idx ASC`, workID)
	if err != nil {
		return AudioWorkManifest{}, err
	}
	defer rows.Close()
	m.Chapters = make([]AudioManifestChapter, 0, max(m.TotalChapters, 0))
	for rows.Next() {
		var ch AudioManifestChapter
		if err := rows.Scan(&ch.Index, &ch.Title, &ch.ChapterURL); err != nil {
			return AudioWorkManifest{}, err
		}
		m.Chapters = append(m.Chapters, ch)
	}
	if err := rows.Err(); err != nil {
		return AudioWorkManifest{}, err
	}
	m.TotalChapters = len(m.Chapters)
	return m, nil
}

// GetAudiobookChapter fetches the bound source and chapter URL for one audiobook chapter index.
func (s *Service) GetAudiobookChapter(ctx context.Context, workID string, chapterIndex int) (AudioChapterRow, error) {
	if chapterIndex < 0 {
		return AudioChapterRow{}, apperr.NotFound("chapter not found")
	}
	var row AudioChapterRow
	var workType string
	err := s.st.R.QueryRowContext(ctx, `
SELECT w.id, w.work_type, ss.source_id, ss.book_url, sc.chapter_idx, sc.title, sc.chapter_url
FROM works w
JOIN serial_sources ss ON ss.work_id = w.id
JOIN serial_chapters sc ON sc.work_id = w.id AND sc.chapter_idx = ?
WHERE w.id = ?`, chapterIndex, workID).Scan(
		&row.WorkID, &workType, &row.SourceID, &row.BookURL, &row.Index, &row.Title, &row.ChapterURL,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AudioChapterRow{}, apperr.NotFound("audio chapter not found")
	}
	if err != nil {
		return AudioChapterRow{}, err
	}
	if workType != string(model.WorkTypeAudiobook) {
		return AudioChapterRow{}, apperr.NotFound("work is not an audiobook")
	}
	return row, nil
}

// UpdateAudiobookTOC replaces an audiobook work's chapter table without fetching audio or building an EPUB.
func (s *Service) UpdateAudiobookTOC(ctx context.Context, workID string, chapters []legado.Chapter, sourceID, bookURL, tocURL string) (AudioTOCUpdateResult, error) {
	if strings.TrimSpace(sourceID) == "" || strings.TrimSpace(bookURL) == "" {
		return AudioTOCUpdateResult{}, apperr.BadRequest("serial: sourceId and bookUrl are required")
	}
	if len(chapters) == 0 {
		return AudioTOCUpdateResult{}, apperr.New(502, "toc_empty", "audio source returned empty chapter list")
	}
	if err := validateAudioChapters(chapters); err != nil {
		return AudioTOCUpdateResult{}, err
	}
	unlock := s.workLocks.lock(workID)
	defer unlock()

	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		return AudioTOCUpdateResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var workType, title, authorsJSON string
	var oldCount int
	var prevUpdatedAt int64
	err = tx.QueryRowContext(ctx, `
SELECT w.work_type, w.title, w.authors, ss.chapter_count, ss.last_updated_at
FROM works w
JOIN serial_sources ss ON ss.work_id = w.id
WHERE w.id = ?`, workID).Scan(&workType, &title, &authorsJSON, &oldCount, &prevUpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AudioTOCUpdateResult{}, apperr.NotFound("audiobook work not found")
	}
	if err != nil {
		return AudioTOCUpdateResult{}, err
	}
	if workType != string(model.WorkTypeAudiobook) {
		return AudioTOCUpdateResult{}, apperr.NotFound("work is not an audiobook")
	}

	// Detect whether any chapter title/url or count actually changed.
	changed := len(chapters) != oldCount
	if !changed {
		rows, qerr := tx.QueryContext(ctx, `SELECT chapter_idx, title, chapter_url FROM serial_chapters WHERE work_id = ? ORDER BY chapter_idx ASC`, workID)
		if qerr != nil {
			return AudioTOCUpdateResult{}, qerr
		}
		idx := 0
		for rows.Next() {
			var ci int
			var ct, cu string
			if serr := rows.Scan(&ci, &ct, &cu); serr != nil {
				_ = rows.Close()
				return AudioTOCUpdateResult{}, serr
			}
			if idx >= len(chapters) || ci != idx || ct != chapters[idx].Title || cu != chapters[idx].URL {
				changed = true
				break
			}
			idx++
		}
		rerr := rows.Err()
		_ = rows.Close()
		if rerr != nil {
			return AudioTOCUpdateResult{}, rerr
		}
		if idx != len(chapters) {
			changed = true
		}
	}

	now := time.Now().UnixMilli()
	if err := insertAudioChaptersTx(ctx, tx, workID, chapters); err != nil {
		return AudioTOCUpdateResult{}, err
	}
	lastUpdated := prevUpdatedAt
	if changed || lastUpdated == 0 {
		lastUpdated = now
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE serial_sources
SET source_id = ?, book_url = ?, toc_url = ?, chapter_count = ?, last_checked_at = ?, last_updated_at = ?
WHERE work_id = ?`, sourceID, bookURL, tocURL, len(chapters), now, lastUpdated, workID); err != nil {
		return AudioTOCUpdateResult{}, err
	}

	bookHash := AudioBookHash(workID)
	if changed {
		if _, err := tx.ExecContext(ctx, `UPDATE works SET updated_at = ? WHERE id = ?`, now, workID); err != nil {
			return AudioTOCUpdateResult{}, err
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE books SET updated_at = ?, synced_at = MAX(?, books.synced_at + 1)
WHERE book_hash = ?`, now, now, bookHash); err != nil {
			return AudioTOCUpdateResult{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return AudioTOCUpdateResult{}, err
	}
	var authors []string
	_ = json.Unmarshal([]byte(authorsJSON), &authors)
	return AudioTOCUpdateResult{
		WorkID:      workID,
		BookHash:    bookHash,
		MetaHash:    ComputeMetaHash(title, strings.Join(authors, ", "), AudioStableIdentifier(workID)),
		Updated:     changed,
		OldChapters: oldCount,
		NewChapters: len(chapters),
	}, nil
}

// SwitchAudiobookSource atomically rebinds an audiobook work to another audio source + TOC.
func (s *Service) SwitchAudiobookSource(ctx context.Context, workID, sourceID, bookURL, tocURL string, chapters []legado.Chapter) error {
	if strings.TrimSpace(sourceID) == "" || strings.TrimSpace(bookURL) == "" {
		return apperr.BadRequest("serial: sourceId and bookUrl are required")
	}
	if len(chapters) == 0 {
		return apperr.New(502, "toc_empty", "target audio source returned empty chapter list")
	}
	if err := validateAudioChapters(chapters); err != nil {
		return err
	}
	unlock := s.workLocks.lock(workID)
	defer unlock()

	tx, err := s.st.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var workType string
	err = tx.QueryRowContext(ctx, `SELECT work_type FROM works WHERE id = ?`, workID).Scan(&workType)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.NotFound("audiobook work not found")
	}
	if err != nil {
		return err
	}
	if workType != string(model.WorkTypeAudiobook) {
		return apperr.NotFound("work is not an audiobook")
	}
	if strings.TrimSpace(tocURL) == "" {
		tocURL = bookURL
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO serial_sources (work_id, source_id, book_url, toc_url, chapter_count, last_checked_at, last_updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(work_id) DO UPDATE SET
  source_id = excluded.source_id,
  book_url = excluded.book_url,
  toc_url = excluded.toc_url,
  chapter_count = excluded.chapter_count,
  last_checked_at = excluded.last_checked_at,
  last_updated_at = excluded.last_updated_at`,
		workID, sourceID, bookURL, tocURL, len(chapters), now, now); err != nil {
		return err
	}
	if err := insertAudioChaptersTx(ctx, tx, workID, chapters); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE works SET updated_at = ? WHERE id = ?`, now, workID); err != nil {
		return err
	}
	bookHash := AudioBookHash(workID)
	if _, err := tx.ExecContext(ctx, `
UPDATE books SET updated_at = ?, synced_at = MAX(?, books.synced_at + 1)
WHERE book_hash = ?`, now, now, bookHash); err != nil {
		return err
	}
	return tx.Commit()
}
