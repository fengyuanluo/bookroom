package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"net/http"
	"slices"
	"strings"
	"time"

	"bookroom/internal/apperr"
	"bookroom/internal/blobstore"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

type applyMode int

const (
	// applyFill writes only empty, unlocked fields (automatic scraping & sibling file fill, docs/adr/0006).
	applyFill applyMode = iota
	// applyFillIfEmpty writes only empty fields regardless of locks (adopting a client-rendered cover).
	applyFillIfEmpty
	// applyLock overwrites and locks: a user edit.
	applyLock
)

func workByHashInTx(ctx context.Context, q *db.Queries, hash string) (db.LibraryBook, db.Work, error) {
	pair, err := q.GetLibraryBookWithWork(ctx, hash)
	if store.IsNotFound(err) {
		return db.LibraryBook{}, db.Work{}, apperr.NotFound("no such book")
	}
	return pair.LibraryBook, pair.Work, err
}

func workByIDInTx(ctx context.Context, q *db.Queries, workID string) (db.Work, error) {
	w, err := q.GetWork(ctx, workID)
	if store.IsNotFound(err) {
		return db.Work{}, apperr.NotFound("no such work")
	}
	return w, err
}

// UpdateMetadata applies a user edit to the work owning hash; every field present is written and locked.
func (s *Service) UpdateMetadata(ctx context.Context, userID, hash string, p model.BookMetadataPatch) (model.Book, error) {
	m := Metadata{}
	var fields []model.MetadataField
	add := func(f model.MetadataField) { fields = append(fields, f) }
	if p.Title != nil {
		if strings.TrimSpace(*p.Title) == "" {
			return model.Book{}, apperr.BadRequest("title cannot be empty")
		}
		m.Title = strings.TrimSpace(*p.Title)
		add(model.MetadataFieldTitle)
	}
	if p.Authors != nil {
		m.Authors = *p.Authors
		add(model.MetadataFieldAuthors)
	}
	if p.Series != nil {
		m.Series = strings.TrimSpace(*p.Series)
		add(model.MetadataFieldSeries)
	}
	if p.SeriesIndex != nil {
		m.SeriesIndex = p.SeriesIndex
		add(model.MetadataFieldSeriesIndex)
	}
	if p.Description != nil {
		m.Description = *p.Description
		add(model.MetadataFieldDescription)
	}
	if p.Publisher != nil {
		m.Publisher = *p.Publisher
		add(model.MetadataFieldPublisher)
	}
	if p.Published != nil {
		m.Published = *p.Published
		add(model.MetadataFieldPublished)
	}
	if p.Language != nil {
		m.Language = *p.Language
		add(model.MetadataFieldLanguage)
	}
	if p.Isbn != nil {
		if *p.Isbn != "" {
			isbn, ok := NormalizeISBN(*p.Isbn)
			if !ok {
				return model.Book{}, apperr.BadRequest("invalid ISBN")
			}
			m.ISBN = isbn
		}
		add(model.MetadataFieldIsbn)
	}
	if p.Tags != nil {
		m.Tags = *p.Tags
		add(model.MetadataFieldTags)
	}
	if p.WorkType != nil {
		m.WorkType = *p.WorkType
		add(model.MetadataFieldWorkType)
	}
	if len(fields) == 0 {
		return model.Book{}, apperr.BadRequest("no fields to update")
	}
	if _, err := s.saveMetadataByHash(ctx, hash, &m, fields, applyLock, ""); err != nil {
		return model.Book{}, err
	}
	return s.GetByHash(ctx, userID, hash)
}

// SetLocks replaces the locked field set of the work owning hash.
func (s *Service) SetLocks(ctx context.Context, userID, hash string, fields []model.MetadataField) (model.Book, error) {
	for _, f := range fields {
		if !ValidField(f) {
			return model.Book{}, apperr.BadRequest("unknown field " + string(f))
		}
	}
	for {
		var preWorkID string
		if lb0, err := s.st.Q.GetLibraryBook(ctx, hash); err == nil {
			preWorkID = lb0.WorkID
		} else if store.IsNotFound(err) {
			return model.Book{}, apperr.NotFound("no such book")
		} else if err != nil {
			return model.Book{}, err
		}

		unlock := s.lockMany(hash, preWorkID)
		err := s.st.Tx(ctx, func(q *db.Queries) error {
			_, w, err := workByHashInTx(ctx, q, hash)
			if err != nil {
				return err
			}
			if w.ID != preWorkID {
				return errRetryLock
			}
			w.LockedFields = encodeFields(slices.Clone(fields))
			w.UpdatedAt = time.Now().UnixMilli()
			return q.UpdateWorkMetadata(ctx, updateWorkParams(&w))
		})
		unlock()
		if errors.Is(err, errRetryLock) {
			continue
		}
		if err != nil {
			return model.Book{}, err
		}
		return s.GetByHash(ctx, userID, hash)
	}
}

// SetCover sets (overwrites and locks) the cover image of the work owning hash, propagating the new cover
// hash to all Readest `books` rows of the work (`PUT /api/v1/books/{hash}/cover`).
func (s *Service) SetCover(ctx context.Context, userID, hash string, data []byte) (model.Book, error) {
	if len(data) == 0 {
		return model.Book{}, apperr.BadRequest("empty cover image")
	}
	if len(data) > maxCoverBytes {
		return model.Book{}, apperr.TooLarge("cover exceeds 10 MiB")
	}
	ext := SniffImage(data)
	if ext == "" {
		return model.Book{}, apperr.Unsupported("unsupported cover image format")
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		if cfg.Width > maxThumbSrcDim || cfg.Height > maxThumbSrcDim ||
			int64(cfg.Width)*int64(cfg.Height) > maxThumbSrcPixels {
			return model.Book{}, apperr.New(http.StatusUnprocessableEntity, "image-too-large", "cover image dimensions exceed maximum limit")
		}
	}
	if _, err := s.saveMetadataByHash(ctx, hash, &Metadata{Cover: data, CoverExt: ext}, []model.MetadataField{model.MetadataFieldCover}, applyLock, ""); err != nil {
		return model.Book{}, err
	}
	return s.GetByHash(ctx, userID, hash)
}

// DeleteCover deletes the cover image of the work owning hash, locks `cover`, clears `cover_hash = NULL`
// across all Readest `books` rows of the work (`cover_mode = -1`), and removes the disk file strictly after
// Tx commit while still holding the work shard lock (`DELETE /api/v1/books/{hash}/cover`).
func (s *Service) DeleteCover(ctx context.Context, userID, hash string) (model.Book, error) {
	for {
		var preWorkID string
		if lb0, err := s.st.Q.GetLibraryBook(ctx, hash); err == nil {
			preWorkID = lb0.WorkID
		} else if store.IsNotFound(err) {
			return model.Book{}, apperr.NotFound("no such book")
		} else if err != nil {
			return model.Book{}, err
		}

		unlock := s.lockMany(hash, preWorkID)
		var oldCoverKey string
		var oldCoverHash string
		err := s.st.Tx(ctx, func(q *db.Queries) error {
			_, w, err := workByHashInTx(ctx, q, hash)
			if err != nil {
				return err
			}
			if w.ID != preWorkID {
				return errRetryLock
			}
			if w.CoverFile != "" {
				oldCoverKey = blobstore.CoverKey(w.CoverFile)
				oldCoverHash = w.CoverHash
			}
			now := time.Now().UnixMilli()
			w.CoverFile = ""
			w.CoverHash = ""
			w.LockedFields = encodeFields(append(decodeFields(w.LockedFields), model.MetadataFieldCover))
			w.UpdatedAt = now
			if err := q.UpdateWorkMetadata(ctx, updateWorkParams(&w)); err != nil {
				return err
			}
			return propagateWork(ctx, q, &w, "", "", now, -1)
		})
		if errors.Is(err, errRetryLock) {
			unlock()
			continue
		}
		if err != nil {
			unlock()
			return model.Book{}, err
		}
		if oldCoverKey != "" {
			s.deleteBlobBestEffort(oldCoverKey)
			s.evictCoverCache(oldCoverKey, oldCoverHash)
		}
		unlock()
		return s.GetByHash(ctx, userID, hash)
	}
}

// SetCoverIfMissing adopts a cover image (e.g. one a Readest client rendered for a PDF) when the work has none.
// It reports whether the cover was taken.
func (s *Service) SetCoverIfMissing(ctx context.Context, hash string, data []byte) (bool, error) {
	ext := SniffImage(data)
	if ext == "" || len(data) > maxCoverBytes {
		return false, nil
	}
	written, err := s.saveMetadataByHash(ctx, hash, &Metadata{Cover: data, CoverExt: ext}, []model.MetadataField{model.MetadataFieldCover}, applyFillIfEmpty, "")
	if err != nil {
		return false, err
	}
	return len(written) > 0, nil
}

// FillMetadata fills empty, unlocked fields of the work owning hash from m.
func (s *Service) FillMetadata(ctx context.Context, hash string, m *Metadata) error {
	if m == nil {
		return nil
	}
	return s.fillFromSeed(ctx, hash, m, nil, "", "")
}

func (s *Service) fillFromSeed(ctx context.Context, hash string, seed *Metadata, cover []byte, coverExt, seedSource string) error {
	var fill Metadata
	if seed != nil {
		fill = *seed
		fill.Title = strings.TrimSpace(fill.Title)
		fill.Authors = cleanList(fill.Authors)
		fill.Series = strings.TrimSpace(fill.Series)
		fill.Description = strings.TrimSpace(fill.Description)
		fill.Publisher = strings.TrimSpace(fill.Publisher)
		fill.Published = strings.TrimSpace(fill.Published)
		fill.Language = strings.TrimSpace(fill.Language)
		fill.Tags = cleanList(fill.Tags)
		if isbn, ok := NormalizeISBN(fill.ISBN); ok {
			fill.ISBN = isbn
		} else {
			fill.ISBN = ""
		}
		if fill.Webnovel != nil && (fill.WorkType == "" || fill.WorkType == model.WorkTypeUnknown) {
			fill.WorkType = model.WorkTypeWebnovel
		}
	}
	if len(cover) > 0 && coverExt != "" && len(fill.Cover) == 0 {
		fill.Cover = cover
		fill.CoverExt = coverExt
	}
	var chosen []model.MetadataField
	for _, f := range AllFields {
		if hasField(&fill, f) {
			chosen = append(chosen, f)
		}
	}
	if len(chosen) == 0 && fill.Webnovel == nil {
		return nil
	}
	if seedSource == "" {
		seedSource = "discover"
	}
	_, err := s.saveMetadataByHash(ctx, hash, &fill, chosen, applyFill, seedSource)
	return err
}

// ApplyMetadata writes scraped metadata to the work owning hash. With lock (a user picked the candidate)
// the chosen fields overwrite and are locked; without lock only empty, unlocked fields are filled.
func (s *Service) ApplyMetadata(ctx context.Context, hash string, m *Metadata, fields []model.MetadataField, lock bool, source string) ([]model.MetadataField, error) {
	chosen := selectPresentFields(m, fields)
	mode := applyFill
	if lock {
		mode = applyLock
	}
	return s.saveMetadataByHash(ctx, hash, m, chosen, mode, source)
}

// ApplyWorkMetadata writes scraped metadata directly to workID (used by the background work-keyed scraper).
func (s *Service) ApplyWorkMetadata(ctx context.Context, workID string, m *Metadata, fields []model.MetadataField, lock bool, source string) ([]model.MetadataField, error) {
	if !IsWorkID(workID) {
		return nil, apperr.NotFound("no such work")
	}
	chosen := selectPresentFields(m, fields)
	mode := applyFill
	if lock {
		mode = applyLock
	}
	unlock := s.lock(workID)
	defer unlock()
	return s.saveMetadataLocked(ctx, func(q *db.Queries) (db.Work, error) {
		return workByIDInTx(ctx, q, workID)
	}, m, chosen, mode, source)
}

func selectPresentFields(m *Metadata, fields []model.MetadataField) []model.MetadataField {
	if len(fields) == 0 {
		fields = AllFields
	}
	var chosen []model.MetadataField
	seen := make(map[model.MetadataField]bool, len(fields))
	for _, f := range fields {
		if !seen[f] && hasField(m, f) {
			seen[f] = true
			chosen = append(chosen, f)
		}
	}
	return chosen
}

// writable filters fields by the apply mode against w.
func writable(w *db.Work, fields []model.MetadataField, mode applyMode) []model.MetadataField {
	return writableWithSource(w, fields, mode, "")
}

func writableWithSource(w *db.Work, fields []model.MetadataField, mode applyMode, newSource string) []model.MetadataField {
	if mode != applyFill && mode != applyFillIfEmpty {
		return fields
	}
	var locked []model.MetadataField
	var sources map[string]string
	if mode == applyFill {
		locked = decodeFields(w.LockedFields)
		sources = DecodeFieldSources(w.FieldSources)
	}
	var out []model.MetadataField
	for _, f := range fields {
		if mode == applyFillIfEmpty {
			if empty(w, f) {
				out = append(out, f)
			}
			continue
		}
		if slices.Contains(locked, f) {
			continue
		}
		if empty(w, f) || (newSource != "" && CanUpgradeFieldSource(sources[string(f)], newSource)) {
			out = append(out, f)
		}
	}
	return out
}

// saveMetadataByHash locks both `hash` and its owning `workID` in canonical shard order across the DB
// transaction and `staged.commit()`, retrying if `MoveFile`/`MergeWorks` concurrently reassigned `hash`.
func (s *Service) saveMetadataByHash(ctx context.Context, hash string, m *Metadata, fields []model.MetadataField, mode applyMode, source string) ([]model.MetadataField, error) {
	for {
		var preWorkID string
		if lb0, err := s.st.Q.GetLibraryBook(ctx, hash); err == nil {
			preWorkID = lb0.WorkID
		} else if !store.IsNotFound(err) {
			return nil, err
		}

		unlock := s.lockMany(hash, preWorkID)
		written, err := s.saveMetadataLocked(ctx, func(q *db.Queries) (db.Work, error) {
			_, w, err := workByHashInTx(ctx, q, hash)
			if err != nil {
				return db.Work{}, err
			}
			if w.ID != preWorkID {
				return db.Work{}, errRetryLock
			}
			return w, nil
		}, m, fields, mode, source)
		unlock()
		if errors.Is(err, errRetryLock) {
			continue
		}
		return written, err
	}
}

// saveMetadataLocked reads the work row inside a write transaction (eliminating lost updates against
// ApplyReadestEdit), applies the writable fields, persists and propagates them, and only replaces/removes
// superseded cover files on disk after the transaction commits while the caller holds the work lock.
func (s *Service) saveMetadataLocked(ctx context.Context, loadWork func(q *db.Queries) (db.Work, error), m *Metadata, fields []model.MetadataField, mode applyMode, source string) ([]model.MetadataField, error) {
	var written []model.MetadataField
	var staged *stagedCover
	prepared := map[string]*preparedCover{}
	defer func() {
		for _, pre := range prepared {
			if pre != nil && pre.createdKey != "" {
				if staged == nil || staged.createdKey != pre.createdKey {
					s.deleteBlobBestEffort(pre.createdKey)
				}
			}
		}
	}()
	for {
		var needCoverWorkID string
		staged = nil
		err := s.st.Tx(ctx, func(q *db.Queries) error {
			w, err := loadWork(q)
			if err != nil {
				return err
			}
			written = writableWithSource(&w, fields, mode, source)
			extraWebnovel := m.Webnovel != nil && w.Webnovel == nil && w.WorkType == string(model.WorkTypeWebnovel) &&
				(mode == applyLock || !slices.Contains(decodeFields(w.LockedFields), model.MetadataFieldWorkType))
			if len(written) == 0 && !extraWebnovel {
				return nil
			}
			coverMode := int64(0)
			for _, f := range written {
				if f == model.MetadataFieldCover {
					pre := prepared[w.ID]
					if pre == nil {
						needCoverWorkID = w.ID
						return errNeedCoverStage
					}
					staged = s.applyPreparedCover(&w, pre)
					coverMode = 1
					continue
				}
				set(&w, m, f)
			}
			if extraWebnovel && w.Webnovel == nil {
				b, _ := json.Marshal(m.Webnovel)
				w.Webnovel = new(string(b))
			}
			if w.Isbn != "" && (w.WorkType == "" || w.WorkType == string(model.WorkTypeUnknown)) {
				w.WorkType = string(model.WorkTypePublished)
			}
			refreshWorkNorms(&w)
			if mode == applyLock {
				w.LockedFields = encodeFields(append(decodeFields(w.LockedFields), written...))
			}
			provenance := source
			if provenance == "" && mode == applyLock {
				provenance = "user"
			}
			if provenance != "" {
				RecordFieldSources(&w, written, provenance)
				w.MetadataSource = provenance
			}
			now := time.Now().UnixMilli()
			w.UpdatedAt = now
			if err := q.UpdateWorkMetadata(ctx, updateWorkParams(&w)); err != nil {
				return err
			}
			return propagateWork(ctx, q, &w, "", "", now, coverMode)
		})
		if errors.Is(err, errNeedCoverStage) && needCoverWorkID != "" {
			pre, perr := s.prepareCoverFile(ctx, needCoverWorkID, m.Cover, m.CoverExt)
			if perr != nil {
				return nil, perr
			}
			prepared[needCoverWorkID] = pre
			continue
		}
		if err != nil {
			staged.abort()
			return nil, err
		}
		if staged != nil {
			if err := staged.commit(); err != nil {
				return nil, err
			}
		}
		return written, nil
	}
}

// propagateWork rewrites the metadata group of every Readest `books` row belonging to work w, excluding
// ONLY `(exceptUser, exceptHash)` ([R1-3]: never propagates file-level page_count; supports tri-state
// coverMode `0` unchanged / `1` set cover / `-1` clear cover to NULL; ensures an admin editing EPUB in
// Readest still propagates to that admin's own PDF row).
func propagateWork(ctx context.Context, q *db.Queries, w *db.Work, exceptUser, exceptHash string, now int64, coverMode int64) error {
	p := db.PropagateWorkMetadataParams{
		Title:      w.Title,
		Author:     strings.Join(decodeList(w.Authors), ", "),
		Tags:       new(w.Tags),
		Metadata:   new(readestWorkMetadata(w)),
		Now:        new(now),
		CoverMode:  coverMode,
		SyncedAt:   now,
		WorkID:     w.ID,
		ExceptUser: exceptUser,
		ExceptHash: exceptHash,
	}
	if coverMode == 1 && w.CoverHash != "" {
		p.CoverHash = new(w.CoverHash)
		p.CoverUpdatedAt = new(w.UpdatedAt)
	}
	return q.PropagateWorkMetadata(ctx, p)
}

func updateWorkParams(w *db.Work) db.UpdateWorkMetadataParams {
	return db.UpdateWorkMetadataParams{
		PrimaryHash: w.PrimaryHash, PinnedHash: w.PinnedHash,
		Title: w.Title, Authors: w.Authors, NormTitle: w.NormTitle, NormAuthor: w.NormAuthor,
		Series: w.Series, SeriesIndex: w.SeriesIndex, Description: w.Description, Publisher: w.Publisher,
		Published: w.Published, Language: w.Language, Isbn: w.Isbn, Tags: w.Tags, WorkType: w.WorkType,
		Webnovel: w.Webnovel, CoverFile: w.CoverFile, CoverHash: w.CoverHash, LockedFields: w.LockedFields,
		MetadataSource: w.MetadataSource, FieldSources: w.FieldSources, UpdatedAt: w.UpdatedAt, ID: w.ID,
	}
}

// ReadestEdit is the metadata group of a Readest books row that won a sync merge.
type ReadestEdit struct {
	Title    string
	Author   string
	Tags     []string
	Metadata json.RawMessage // Readest BookMetadata, may be empty
}

func isNullRawJSON(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// ApplyReadestEdit writes an admin's metadata edit made in Readest back to the work owning hash, locks the
// changed fields (supporting clearing Authors, Language, ISBN, and Series+SeriesIndex), and propagates them
// across the work's `books` rows—refreshing `(userID, hash)` itself whenever any pushed field was rejected or
// canonicalized so an admin's formats never split.
func ApplyReadestEdit(ctx context.Context, q *db.Queries, hash, userID string, e ReadestEdit, now int64) error {
	pair, err := q.GetLibraryBookWithWork(ctx, hash)
	if store.IsNotFound(err) {
		return nil // not a library book: nothing to write back
	}
	if err != nil {
		return err
	}
	w := pair.Work
	var rawMD map[string]json.RawMessage
	var md struct {
		Language    any      `json:"language"`
		Publisher   string   `json:"publisher"`
		Published   string   `json:"published"`
		Description string   `json:"description"`
		ISBN        string   `json:"isbn"`
		Series      string   `json:"series"`
		SeriesIndex *float64 `json:"seriesIndex"`
	}
	if len(e.Metadata) > 0 {
		_ = json.Unmarshal(e.Metadata, &rawMD)
		_ = json.Unmarshal(e.Metadata, &md)
	}
	m := Metadata{
		Title:       strings.TrimSpace(e.Title),
		Authors:     splitReadestAuthors(e.Author),
		Tags:        e.Tags,
		Publisher:   strings.TrimSpace(md.Publisher),
		Published:   strings.TrimSpace(md.Published),
		Description: md.Description,
		Series:      strings.TrimSpace(md.Series),
		SeriesIndex: md.SeriesIndex,
	}

	hasKey := func(k string) bool {
		_, ok := rawMD[k]
		return ok
	}

	langValid := false
	if hasKey("language") {
		switch v := md.Language.(type) {
		case nil:
			m.Language = ""
			langValid = true
		case string:
			m.Language = strings.TrimSpace(v)
			langValid = true
		case []any:
			langValid = true
			if len(v) > 0 {
				if s, ok := v[0].(string); ok {
					m.Language = strings.TrimSpace(s)
				}
			}
		}
	}

	isbnValid := false
	if hasKey("isbn") {
		rawISBN := strings.TrimSpace(md.ISBN)
		if isNullRawJSON(rawMD["isbn"]) || rawISBN == "" {
			m.ISBN = ""
			isbnValid = true
		} else if isbn, ok := NormalizeISBN(rawISBN); ok {
			m.ISBN = isbn
			isbnValid = true
		}
	}

	before := w
	var changed []model.MetadataField
	check := func(f model.MetadataField, differs bool, present bool) {
		if present && differs {
			set(&w, &m, f)
			changed = append(changed, f)
		}
	}

	check(model.MetadataFieldTitle, m.Title != before.Title, m.Title != "")
	check(model.MetadataFieldAuthors, encodeList(m.Authors) != before.Authors, true)
	check(model.MetadataFieldTags, encodeList(m.Tags) != before.Tags, e.Tags != nil)
	if len(rawMD) > 0 {
		check(model.MetadataFieldDescription, m.Description != before.Description, hasKey("description"))
		check(model.MetadataFieldPublisher, m.Publisher != before.Publisher, hasKey("publisher"))
		check(model.MetadataFieldPublished, m.Published != before.Published, hasKey("published"))
		check(model.MetadataFieldLanguage, m.Language != before.Language, hasKey("language") && langValid)
		check(model.MetadataFieldSeries, m.Series != before.Series, hasKey("series"))
		check(model.MetadataFieldSeriesIndex, !float64PtrEq(m.SeriesIndex, before.SeriesIndex), hasKey("seriesIndex"))
		check(model.MetadataFieldIsbn, m.ISBN != before.Isbn, hasKey("isbn") && isbnValid)
		// Clearing Series automatically clears orphaned SeriesIndex even when seriesIndex was omitted.
		if hasKey("series") && w.Series == "" && w.SeriesIndex != nil {
			w.SeriesIndex = nil
			if !slices.Contains(changed, model.MetadataFieldSeriesIndex) {
				changed = append(changed, model.MetadataFieldSeriesIndex)
			}
		}
	}

	canonicalAuthor := strings.Join(decodeList(w.Authors), ", ")
	needsSelfRefresh := (m.Title == "" && w.Title != "") ||
		e.Title != w.Title ||
		e.Author != canonicalAuthor ||
		(hasKey("isbn") && (!isbnValid || md.ISBN != w.Isbn)) ||
		(hasKey("language") && !langValid) ||
		(hasKey("series") && w.Series == "" && (!hasKey("seriesIndex") || md.SeriesIndex != nil))

	if len(changed) == 0 {
		if needsSelfRefresh {
			return propagateWork(ctx, q, &w, "", "", now, 0)
		}
		return nil
	}
	if w.Isbn != "" && (w.WorkType == "" || w.WorkType == string(model.WorkTypeUnknown)) {
		w.WorkType = string(model.WorkTypePublished)
	}
	refreshWorkNorms(&w)
	w.LockedFields = encodeFields(append(decodeFields(w.LockedFields), changed...))
	w.UpdatedAt = now
	if err := q.UpdateWorkMetadata(ctx, updateWorkParams(&w)); err != nil {
		return err
	}
	exceptU, exceptH := userID, hash
	if needsSelfRefresh {
		exceptU, exceptH = "", ""
	}
	return propagateWork(ctx, q, &w, exceptU, exceptH, now, 0)
}

func float64PtrEq(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// splitReadestAuthors splits Readest's joined author string (", ", " and ", " & ", "、").
func splitReadestAuthors(s string) []string {
	s = strings.NewReplacer(" and ", ",", " & ", ",", "、", ",").Replace(s)
	return cleanList(strings.Split(s, ","))
}
