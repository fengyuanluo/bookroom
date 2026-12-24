package library

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"bookroom/internal/apperr"
	sdkhash "bookroom/internal/hash"
	"bookroom/internal/model"
	"bookroom/internal/searchrank"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// workColumns is the column list of `works` in `db.Work` field order.
const workColumns = `w.id, w.primary_hash, w.pinned_hash, w.title, w.authors, w.norm_title, w.norm_author,
w.series, w.series_index, w.description, w.publisher, w.published, w.language, w.isbn, w.tags, w.work_type,
w.webnovel, w.cover_file, w.cover_hash, w.locked_fields, w.metadata_source, w.created_at, w.updated_at`

type workUserRow struct {
	stateWorkID   *string
	groupName     *string
	readingStatus *string
	progress      *string
	progressHash  *string
	lastReadAt    *int64
}

func scanWorkWithState(sc interface{ Scan(...any) error }) (db.Work, workUserRow, error) {
	var w db.Work
	var u workUserRow
	err := sc.Scan(
		&w.ID, &w.PrimaryHash, &w.PinnedHash, &w.Title, &w.Authors, &w.NormTitle, &w.NormAuthor,
		&w.Series, &w.SeriesIndex, &w.Description, &w.Publisher, &w.Published, &w.Language, &w.Isbn,
		&w.Tags, &w.WorkType, &w.Webnovel, &w.CoverFile, &w.CoverHash, &w.LockedFields, &w.MetadataSource,
		&w.CreatedAt, &w.UpdatedAt,
		&u.stateWorkID, &u.groupName, &u.readingStatus, &u.progress, &u.progressHash, &u.lastReadAt,
	)
	return w, u, err
}

const workUserSelectCols = workColumns + `, u.work_id, u.group_name, u.reading_status, u.progress, u.progress_book_hash, u.last_read_at`
const workUserJoin = ` FROM works w LEFT JOIN user_work_states u ON u.user_id = ? AND u.work_id = w.id`

// Get returns the single-file Book view for hash (`resp.Hash == hash`, `AddedAt = lb.CreatedAt`).
func (s *Service) Get(ctx context.Context, userID, hash string) (model.Book, error) {
	return s.GetByHash(ctx, userID, hash)
}

// GetByHash returns the single-file Book view for hash: top-level file fields project `{hash}` itself
// (`AddedAt = lb.CreatedAt`), while bibliographic metadata, `files[]`, and `state` come from its work ([R1-8]).
// Virtual audiobook works (format LEGADOAUDIO, no library_books row) resolve by works.primary_hash.
func (s *Service) GetByHash(ctx context.Context, userID, hash string) (model.Book, error) {
	pair, err := s.st.Q.GetLibraryBookWithWork(ctx, hash)
	if store.IsNotFound(err) {
		var workID string
		werr := s.st.R.QueryRowContext(ctx,
			`SELECT id FROM works WHERE primary_hash = ? AND work_type = 'audiobook' LIMIT 1`,
			hash).Scan(&workID)
		if werr != nil {
			if store.IsNotFound(werr) {
				return model.Book{}, apperr.NotFound("no such book")
			}
			return model.Book{}, werr
		}
		return s.GetWork(ctx, userID, workID)
	}
	if err != nil {
		return model.Book{}, err
	}
	if pair.LibraryBook.SupersededAt != nil {
		return model.Book{}, apperr.NotFound("no such book")
	}
	u, err := s.loadWorkUserRow(ctx, userID, pair.Work.ID)
	if err != nil {
		return model.Book{}, err
	}
	books, err := s.hydrateWorks(ctx, userID, []db.Work{pair.Work}, []workUserRow{u}, "", hash, true)
	if err != nil {
		return model.Book{}, err
	}
	return books[0], nil
}

// GetWork returns the work view for workID: top-level file fields project the work's primary file
// (`AddedAt = w.CreatedAt`).
func (s *Service) GetWork(ctx context.Context, userID, workID string) (model.Book, error) {
	if !IsWorkID(workID) {
		return model.Book{}, apperr.NotFound("no such work")
	}
	w, err := s.st.Q.GetWork(ctx, workID)
	if store.IsNotFound(err) {
		return model.Book{}, apperr.NotFound("no such work")
	}
	if err != nil {
		return model.Book{}, err
	}
	u, err := s.loadWorkUserRow(ctx, userID, w.ID)
	if err != nil {
		return model.Book{}, err
	}
	books, err := s.hydrateWorks(ctx, userID, []db.Work{w}, []workUserRow{u}, "", "", true)
	if err != nil {
		return model.Book{}, err
	}
	return books[0], nil
}

func (s *Service) loadWorkUserRow(ctx context.Context, userID, workID string) (workUserRow, error) {
	if userID == "" {
		return workUserRow{}, nil
	}
	uws, err := s.st.Q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: userID, WorkID: workID})
	if store.IsNotFound(err) {
		return workUserRow{}, nil
	}
	if err != nil {
		return workUserRow{}, err
	}
	return workUserRow{
		stateWorkID:   &uws.WorkID,
		groupName:     &uws.GroupName,
		readingStatus: &uws.ReadingStatus,
		progress:      uws.Progress,
		progressHash:  uws.ProgressBookHash,
		lastReadAt:    uws.LastReadAt,
	}, nil
}

type fileReadingProgress struct {
	pair       []float64
	lastReadAt *time.Time
	readAtMs   *int64
}

// hydrateWorks batch-loads `library_books` (and per-file reading progress from `LiveUserWorkFiles`) for a
// slice of works and constructs `model.Book` items.
//   - When fixedFileHash != "", top-level file attributes project that exact hash (`AddedAt = lb.CreatedAt`).
//   - Otherwise, top-level file attributes project `PickRepresentativeFile(files, w.PrimaryHash, formatFilter)`
//     and `AddedAt = w.CreatedAt`.
func (s *Service) hydrateWorks(ctx context.Context, userID string, works []db.Work, states []workUserRow, formatFilter, fixedFileHash string, alwaysQueryLiveFiles bool) ([]model.Book, error) {
	if len(works) == 0 {
		return []model.Book{}, nil
	}
	workIDs := make([]string, len(works))
	var liveQueryWorkIDs []string
	for i := range works {
		workIDs[i] = works[i].ID
		if userID != "" && (alwaysQueryLiveFiles || (i < len(states) && states[i].stateWorkID != nil)) {
			liveQueryWorkIDs = append(liveQueryWorkIDs, works[i].ID)
		}
	}

	filesByWork := make(map[string][]db.LibraryBook, len(works))
	const batch = 500
	for start := 0; start < len(workIDs); start += batch {
		rows, err := s.st.Q.ListLibraryBooksByWorks(ctx, workIDs[start:min(start+batch, len(workIDs))])
		if err != nil {
			return nil, err
		}
		for i := range rows {
			filesByWork[rows[i].WorkID] = append(filesByWork[rows[i].WorkID], rows[i])
		}
	}

	fileProgressByHash := map[string]fileReadingProgress{}
	if userID != "" && len(liveQueryWorkIDs) > 0 {
		for start := 0; start < len(liveQueryWorkIDs); start += batch {
			liveRows, err := s.st.Q.LiveUserWorkFiles(ctx, db.LiveUserWorkFilesParams{
				UserID:  userID,
				WorkIds: liveQueryWorkIDs[start:min(start+batch, len(liveQueryWorkIDs))],
			})
			if err != nil {
				return nil, err
			}
			for i := range liveRows {
				r := &liveRows[i]
				pair, _, readAt, ok := EffectiveFileReading(r.Book.Progress, r.Book.UpdatedAt, r.CfgProgress, r.CfgUpdatedAt, r.CfgDeletedAt)
				if !ok {
					continue
				}
				fp := fileReadingProgress{pair: pair, readAtMs: readAt}
				if readAt != nil {
					fp.lastReadAt = new(time.UnixMilli(*readAt).UTC())
				}
				fileProgressByHash[r.Book.BookHash] = fp
			}
		}
	}

	out := make([]model.Book, len(works))
	for i := range works {
		w := &works[i]
		var u *workUserRow
		if i < len(states) {
			u = &states[i]
		}
		sortedFiles := SortWorkFiles(filesByWork[w.ID], w.PrimaryHash)

		var rep db.LibraryBook
		addedAt := time.UnixMilli(w.CreatedAt).UTC()
		fixedFound := false
		if fixedFileHash != "" {
			for j := range sortedFiles {
				if sortedFiles[j].Hash == fixedFileHash {
					rep = sortedFiles[j]
					addedAt = time.UnixMilli(rep.CreatedAt).UTC()
					fixedFound = true
					break
				}
			}
		}
		if !fixedFound {
			rep = PickRepresentativeFile(sortedFiles, w.PrimaryHash, formatFilter)
		}
		if len(sortedFiles) == 0 && w.WorkType == string(model.WorkTypeAudiobook) {
			rep = db.LibraryBook{
				Hash:             w.PrimaryHash,
				WorkID:           w.ID,
				Format:           string(model.BookFormatLEGADOAUDIO),
				OriginalFilename: "bookroom-audio://" + w.ID,
				CreatedAt:        w.CreatedAt,
				UpdatedAt:        w.UpdatedAt,
			}
		}

		apiFiles := make([]model.BookFile, len(sortedFiles))
		for j := range sortedFiles {
			f := &sortedFiles[j]
			bf := model.BookFile{
				Hash:             f.Hash,
				Format:           model.BookFormat(f.Format),
				Size:             f.Size,
				OriginalFilename: nonEmpty(f.OriginalFilename),
				IsPrimary:        f.Hash == w.PrimaryHash,
				IsPinned:         w.PinnedHash != nil && *w.PinnedHash == f.Hash,
				AddedAt:          time.UnixMilli(f.CreatedAt).UTC(),
			}
			if f.PageCount != nil {
				bf.PageCount = new(int(*f.PageCount))
			}
			if fp, ok := fileProgressByHash[f.Hash]; ok {
				pCopy := slices.Clone(fp.pair)
				bf.Progress = &pCopy
				bf.LastReadAt = fp.lastReadAt
			}
			apiFiles[j] = bf
		}

		out[i] = workToAPIBook(w, &rep, addedAt, apiFiles, u)
	}
	return out, nil
}

func workToAPIBook(w *db.Work, rep *db.LibraryBook, addedAt time.Time, apiFiles []model.BookFile, u *workUserRow) model.Book {
	wid := w.ID
	authors := decodeList(w.Authors)
	wk := searchrank.ComputeWorkKey(searchrank.WorkKeyInput{
		Title:       w.Title,
		Authors:     authors,
		ISBN:        w.Isbn,
		SeriesIndex: w.SeriesIndex,
		FallbackID:  w.ID,
		WorkType:    w.WorkType,
	})
	b := model.Book{
		WorkId:           &wid,
		WorkKey:          &wk,
		Hash:             rep.Hash,
		Format:           model.BookFormat(rep.Format),
		Size:             rep.Size,
		OriginalFilename: nonEmpty(rep.OriginalFilename),
		Title:            w.Title,
		Authors:          authors,
		Tags:             decodeList(w.Tags),
		WorkType:         model.WorkType(w.WorkType),
		HasCover:         w.CoverFile != "",
		CoverHash:        coverHashIfPresent(w),
		LockedFields:     fieldStrings(decodeFields(w.LockedFields)),
		AddedAt:          addedAt,
		UpdatedAt:        time.UnixMilli(w.UpdatedAt).UTC(),
		Series:           nonEmpty(w.Series),
		SeriesIndex:      w.SeriesIndex,
		Description:      nonEmpty(w.Description),
		Publisher:        nonEmpty(w.Publisher),
		Published:        nonEmpty(w.Published),
		Language:         nonEmpty(w.Language),
		Isbn:             nonEmpty(w.Isbn),
		MetadataSource:   nonEmpty(w.MetadataSource),
		Files:            &apiFiles,
	}
	if sdkhash.IsValidBookHash(rep.Hash) {
		v := rep.Hash
		b.VerifiedPartialMd5 = &v
	}
	if rep.PageCount != nil {
		b.PageCount = new(int(*rep.PageCount))
	}
	if w.Webnovel != nil {
		var wn model.WebnovelInfo
		if json.Unmarshal([]byte(*w.Webnovel), &wn) == nil {
			b.Webnovel = &wn
		}
	}
	if u != nil {
		if u.groupName != nil {
			if s := NormalizeShelf(*u.groupName); s != "" {
				b.State.Shelf = &s
			}
		}
		if u.readingStatus != nil && *u.readingStatus != "" {
			b.State.ReadingStatus = new(model.ReadingStatus(*u.readingStatus))
		}
		if pair, _, ok := ValidProgress2Tuple(u.progress); ok {
			b.State.Progress = &pair
			if u.progressHash != nil && *u.progressHash != "" {
				h := *u.progressHash
				b.State.LastReadHash = &h
			}
			if u.lastReadAt != nil {
				b.State.LastReadAt = new(time.UnixMilli(*u.lastReadAt).UTC())
			}
		}
	}
	return b
}

func coverHashIfPresent(w *db.Work) *string {
	if w == nil || w.CoverFile == "" || w.CoverHash == "" {
		return nil
	}
	return new(w.CoverHash)
}

// ListQuery filters and orders a work listing.
type ListQuery struct {
	Q               string
	Precision       *bool
	Shelf           *string
	Recursive       bool
	Tag             string
	Tags            []string
	Format          string
	Status          string
	WorkType        string
	ExcludeWorkType string
	Sort            string // added, updated, title, author, lastRead, relevance
	Desc            bool
	Cursor          string
	Limit           int
	Impossible      bool
}

func (q ListQuery) precisionEnabled() bool {
	return q.Precision == nil || *q.Precision
}

// sortKey is one list order: its ORDER BY expression, keyset column + placeholder expression, and work row accessor.
// Keeping `COLLATE NOCASE` on the bound parameter `(w.title, w.id) > (? COLLATE NOCASE, ?)` rather than wrapping the
// left column preserves SQLite's B-tree range SEARCH on `works_title (title COLLATE NOCASE, id)`.
type sortKey struct {
	orderExpr string
	keyCol    string
	argExpr   string
	value     func(w *db.Work, u workUserRow) any
}

var sortKeys = map[string]sortKey{
	"added":   {"w.created_at", "w.created_at", "?", func(w *db.Work, _ workUserRow) any { return w.CreatedAt }},
	"updated": {"w.updated_at", "w.updated_at", "?", func(w *db.Work, _ workUserRow) any { return w.UpdatedAt }},
	"title":   {"w.title COLLATE NOCASE", "w.title", "? COLLATE NOCASE", func(w *db.Work, _ workUserRow) any { return w.Title }},
	"author":  {"w.authors COLLATE NOCASE", "w.authors", "? COLLATE NOCASE", func(w *db.Work, _ workUserRow) any { return w.Authors }},
	"lastRead": {
		"COALESCE(u.last_read_at, 0)", "COALESCE(u.last_read_at, 0)", "?",
		func(_ *db.Work, u workUserRow) any { return msPtr(u.lastReadAt) },
	},
}

// cursor is the decoded list cursor: an offset, or the sort value and work id (`w`) of the last work returned.
// Legacy `h` cursors from pre-work clients are explicitly rejected with 400 Bad Request ([R1-10]).
type cursor struct {
	Offset     int    `json:"o,omitempty"`
	Sort       string `json:"s,omitempty"`
	Desc       bool   `json:"d,omitempty"`
	Num        *int64 `json:"n,omitempty"`
	Str        string `json:"t,omitempty"`
	WorkID     string `json:"w,omitempty"`
	LegacyHash string `json:"h,omitempty"`
}

func (c cursor) encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// MaxListOffset bounds offset-based cursors and explore page numbers so deep OFFSET
// scans cannot exhaust CPU/I/O. Callers needing deeper traversal use keyset cursors.
const (
	MaxListOffset        = 100_000
	maxPrecisionScanRows = 4000
)

// EncodeCursor is the opaque cursor of a list offset (OPDS pages).
func EncodeCursor(offset int) string { return cursor{Offset: offset}.encode() }

func decodeCursor(s string) (cursor, error) {
	var c cursor
	if s == "" {
		return c, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(b, &c) != nil || c.Offset < 0 || c.Offset > MaxListOffset {
		return c, apperr.BadRequest("invalid cursor")
	}
	if c.LegacyHash != "" || (c.WorkID != "" && !IsWorkID(c.WorkID)) {
		return c, apperr.BadRequest("invalid cursor")
	}
	return c, nil
}

// filter is a WHERE fragment with its arguments.
type filter struct {
	where []string
	args  []any
}

func (f *filter) add(cond string, args ...any) {
	f.where = append(f.where, cond)
	f.args = append(f.args, args...)
}

func (f *filter) and() string {
	if len(f.where) == 0 {
		return ""
	}
	return " AND " + strings.Join(f.where, " AND ")
}

// List returns one page of works from the shared library with the user's active shelf/status/progress state.
// Pages are keyset-paged on `(sort_col, w.id)` with zero `GROUP BY` so deep pages cost the same as page 1.
func (s *Service) List(ctx context.Context, userID string, lq ListQuery) (model.BookPage, error) {
	hasQuery := strings.TrimSpace(lq.Q) != ""
	if lq.Sort == "" && hasQuery {
		lq.Sort = "relevance"
	}
	if lq.Sort == "relevance" {
		if !hasQuery {
			lq.Sort = "added"
		} else {
			return s.listRelevance(ctx, userID, lq)
		}
	}
	cur, err := decodeCursor(lq.Cursor)
	if err != nil {
		return model.BookPage{}, err
	}
	if lq.Limit <= 0 || lq.Limit > 500 {
		lq.Limit = 50
	}
	if _, ok := sortKeys[lq.Sort]; !ok {
		lq.Sort = "added"
	}
	key := sortKeys[lq.Sort]
	keyset := cur.WorkID != ""
	if cur.Sort != "" && (cur.Sort != lq.Sort || cur.Desc != lq.Desc) {
		return model.BookPage{}, apperr.BadRequest("cursor belongs to another sort order")
	}
	if lq.Impossible {
		return model.BookPage{Items: []model.Book{}, Total: 0}, nil
	}
	if hasQuery && lq.precisionEnabled() && !queryHasSearchSignal(lq.Q) {
		return model.BookPage{Items: []model.Book{}, Total: 0}, nil
	}

	lib, user, unshelved := buildListFilters(lq)

	if hasQuery && lq.precisionEnabled() {
		total, err := s.count(ctx, userID, &lib, &user, unshelved)
		if err != nil {
			return model.BookPage{}, err
		}
		if total == 0 {
			return model.BookPage{Items: []model.Book{}, Total: 0}, nil
		}
		return s.listKeysetPrecision(ctx, userID, lq, cur, key, keyset, &lib, &user, total)
	}
	// F-35: COUNT and the page query are independent; run them concurrently on the
	// read pool instead of serializing 2 full predicate scans.
	type countResult struct {
		n   int
		err error
	}
	countCh := make(chan countResult, 1)
	go func() {
		n, err := s.count(ctx, userID, &lib, &user, unshelved)
		countCh <- countResult{n, err}
	}()
	page, pageErr := s.listKeyset(ctx, userID, lq, cur, key, keyset, &lib, &user, 0, false)
	cr := <-countCh
	if pageErr != nil {
		return model.BookPage{}, pageErr
	}
	if cr.err != nil {
		return model.BookPage{}, cr.err
	}
	page.Total = cr.n
	if page.Items == nil {
		page.Items = []model.Book{}
	}
	return page, nil
}

func (s *Service) listKeyset(ctx context.Context, userID string, lq ListQuery, cur cursor, key sortKey, keyset bool, lib, user *filter, total int, rankPage bool) (model.BookPage, error) {
	dir, cmpOp := " ASC", ">"
	if lq.Desc {
		dir, cmpOp = " DESC", "<"
	}
	page := filter{args: []any{userID}}
	page.where = append(page.where, lib.where...)
	page.args = append(page.args, lib.args...)
	page.where = append(page.where, user.where...)
	page.args = append(page.args, user.args...)
	if keyset {
		var v any = cur.Str
		if cur.Num != nil {
			v = *cur.Num
		}
		// A row-value comparison is a single range on the (sort column, id) index.
		page.add(fmt.Sprintf("(%s, w.id) %s (%s, ?)", key.keyCol, cmpOp, key.argExpr), v, cur.WorkID)
	}
	where := ""
	if len(page.where) > 0 {
		where = " WHERE " + strings.Join(page.where, " AND ")
	}
	query := `SELECT ` + workUserSelectCols + workUserJoin +
		where + ` ORDER BY ` + key.orderExpr + dir + `, w.id` + dir + ` LIMIT ? OFFSET ?`
	rows, err := s.st.QueryRead(ctx, query, append(page.args, lq.Limit+1, cur.Offset)...)
	if err != nil {
		return model.BookPage{}, err
	}
	defer rows.Close()

	pageWorks := make([]db.Work, 0, lq.Limit)
	pageStates := make([]workUserRow, 0, lq.Limit)
	var last db.Work
	var lastState workUserRow
	more := false
	for rows.Next() {
		if len(pageWorks) == lq.Limit {
			more = true
			break
		}
		w, u, err := scanWorkWithState(rows)
		if err != nil {
			return model.BookPage{}, err
		}
		pageWorks = append(pageWorks, w)
		pageStates = append(pageStates, u)
		last = w
		lastState = u
	}
	if err := rows.Err(); err != nil {
		return model.BookPage{}, err
	}
	if err := rows.Close(); err != nil {
		return model.BookPage{}, err
	}

	items, err := s.hydrateWorks(ctx, userID, pageWorks, pageStates, lq.Format, "", false)
	if err != nil {
		return model.BookPage{}, err
	}
	if strings.TrimSpace(lq.Q) != "" {
		items = scoreFilterAndRankBooks(lq.Q, items, false, rankPage)
	}
	out := model.BookPage{Items: items, Total: total}
	if more {
		next := cursor{Offset: cur.Offset + lq.Limit, Sort: lq.Sort, Desc: lq.Desc}
		next = cursor{Sort: lq.Sort, Desc: lq.Desc, WorkID: last.ID}
		switch v := key.value(&last, lastState).(type) {
		case int64:
			next.Num = &v
		case string:
			next.Str = v
		}
		out.NextCursor = new(next.encode())
	}
	return out, nil
}

// listKeysetPrecision pushes precision=true relevance filtering BEFORE pagination so pages never return
// empty 0-item slices with drifting totals when SQL LIKE matches BucketNone rows (SRV-LIB-003/004).
func (s *Service) listKeysetPrecision(ctx context.Context, userID string, lq ListQuery, cur cursor, key sortKey, keyset bool, lib, user *filter, sqlTotal int) (model.BookPage, error) {
	dir, cmpOp := " ASC", ">"
	if lq.Desc {
		dir, cmpOp = " DESC", "<"
	}

	// For candidate sets within maxRelevanceCandidate, score and filter all rows first so total is exact and
	// deterministic across every page.
	if sqlTotal <= maxRelevanceCandidate {
		base := filter{args: []any{userID}}
		base.where = append(base.where, lib.where...)
		base.args = append(base.args, lib.args...)
		base.where = append(base.where, user.where...)
		base.args = append(base.args, user.args...)
		where := ""
		if len(base.where) > 0 {
			where = " WHERE " + strings.Join(base.where, " AND ")
		}
		query := `SELECT ` + workUserSelectCols + workUserJoin +
			where + ` ORDER BY ` + key.orderExpr + dir + `, w.id` + dir + ` LIMIT ?`
		rows, err := s.st.QueryRead(ctx, query, append(base.args, maxRelevanceCandidate)...)
		if err != nil {
			return model.BookPage{}, err
		}
		defer rows.Close()

		type matchedWork struct {
			work   db.Work
			state  workUserRow
			detail searchrank.ScoreBreakdown
		}
		pq := searchrank.PrepareQuery(boundedSearchQuery(lq.Q))
		listCache := make(map[string][]string, 64)
		matched := make([]matchedWork, 0, min(sqlTotal, maxRelevanceCandidate))
		for rows.Next() {
			w, u, err := scanWorkWithState(rows)
			if err != nil {
				return model.BookPage{}, err
			}
			cand := relevanceCandFromFields(w.Title, w.Authors, w.Series, w.Description, w.Isbn, w.Tags, w.CoverFile != "", listCache)
			detail := searchrank.ScorePrepared(pq, cand)
			if detail.Bucket == searchrank.BucketNone {
				continue
			}
			matched = append(matched, matchedWork{work: w, state: u, detail: detail})
		}
		if err := rows.Err(); err != nil {
			return model.BookPage{}, err
		}
		if err := rows.Close(); err != nil {
			return model.BookPage{}, err
		}

		filteredTotal := len(matched)
		start := 0
		if keyset {
			start = filteredTotal
			for i := range matched {
				if workAfterKeysetCursor(&matched[i].work, matched[i].state, lq.Sort, lq.Desc, cur) {
					start = i
					break
				}
			}
		} else {
			start = min(cur.Offset, filteredTotal)
		}
		end := min(start+lq.Limit, filteredTotal)
		more := end < filteredTotal

		pageWorks := make([]db.Work, 0, end-start)
		pageStates := make([]workUserRow, 0, end-start)
		for i := start; i < end; i++ {
			pageWorks = append(pageWorks, matched[i].work)
			pageStates = append(pageStates, matched[i].state)
		}
		items, err := s.hydrateWorks(ctx, userID, pageWorks, pageStates, lq.Format, "", false)
		if err != nil {
			return model.BookPage{}, err
		}
		for i := range items {
			attachRelevanceScore(&items[i], matched[start+i].detail)
		}
		out := model.BookPage{Items: items, Total: filteredTotal}
		if more && len(pageWorks) > 0 {
			last := pageWorks[len(pageWorks)-1]
			lastState := pageStates[len(pageStates)-1]
			next := cursor{Sort: lq.Sort, Desc: lq.Desc, WorkID: last.ID}
			switch v := key.value(&last, lastState).(type) {
			case int64:
				next.Num = &v
			case string:
				next.Str = v
			}
			out.NextCursor = new(next.encode())
		}
		return out, nil
	}

	// Large candidate set (> maxRelevanceCandidate): stream ordered batches in SQL until Limit+1 precision matches
	// are collected, keeping total fixed at sqlTotal (never drifting per page).
	batchSize := max(lq.Limit*2, 128)
	if batchSize > 500 {
		batchSize = 500
	}
	type matchedWork struct {
		work   db.Work
		state  workUserRow
		detail searchrank.ScoreBreakdown
	}
	pq := searchrank.PrepareQuery(boundedSearchQuery(lq.Q))
	listCache := make(map[string][]string, 64)
	collected := make([]matchedWork, 0, lq.Limit+1)
	curBatch := cur
	useKeyset := keyset
	sqlOffset := cur.Offset
	scanned := 0
	budgetExhausted := false
	var lastScanned db.Work
	var lastScannedState workUserRow
	hasLastScanned := false

	for len(collected) < lq.Limit+1 && scanned < maxPrecisionScanRows {
		if err := ctx.Err(); err != nil {
			return model.BookPage{}, err
		}
		page := filter{args: []any{userID}}
		page.where = append(page.where, lib.where...)
		page.args = append(page.args, lib.args...)
		page.where = append(page.where, user.where...)
		page.args = append(page.args, user.args...)
		if useKeyset {
			var v any = curBatch.Str
			if curBatch.Num != nil {
				v = *curBatch.Num
			}
			page.add(fmt.Sprintf("(%s, w.id) %s (%s, ?)", key.keyCol, cmpOp, key.argExpr), v, curBatch.WorkID)
		}
		where := ""
		if len(page.where) > 0 {
			where = " WHERE " + strings.Join(page.where, " AND ")
		}
		query := `SELECT ` + workUserSelectCols + workUserJoin +
			where + ` ORDER BY ` + key.orderExpr + dir + `, w.id` + dir + ` LIMIT ? OFFSET ?`
		offsetArg := 0
		if !useKeyset {
			offsetArg = sqlOffset
		}
		limitBatch := min(batchSize, maxPrecisionScanRows-scanned)
		rows, err := s.st.QueryRead(ctx, query, append(page.args, limitBatch, offsetArg)...)
		if err != nil {
			return model.BookPage{}, err
		}

		fetched := 0
		var lastRaw db.Work
		var lastRawState workUserRow
		for rows.Next() {
			fetched++
			w, u, err := scanWorkWithState(rows)
			if err != nil {
				rows.Close()
				return model.BookPage{}, err
			}
			lastRaw = w
			lastRawState = u
			if len(collected) < lq.Limit+1 {
				cand := relevanceCandFromFields(w.Title, w.Authors, w.Series, w.Description, w.Isbn, w.Tags, w.CoverFile != "", listCache)
				detail := searchrank.ScorePrepared(pq, cand)
				if detail.Bucket != searchrank.BucketNone {
					collected = append(collected, matchedWork{work: w, state: u, detail: detail})
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return model.BookPage{}, err
		}
		if err := rows.Close(); err != nil {
			return model.BookPage{}, err
		}
		scanned += fetched
		if fetched > 0 {
			lastScanned = lastRaw
			lastScannedState = lastRawState
			hasLastScanned = true
		}
		if fetched < limitBatch {
			break
		}
		if len(collected) < lq.Limit+1 && scanned >= maxPrecisionScanRows {
			budgetExhausted = true
			break
		}
		if key.value != nil {
			useKeyset = true
			curBatch = cursor{Sort: lq.Sort, Desc: lq.Desc, WorkID: lastRaw.ID}
			switch v := key.value(&lastRaw, lastRawState).(type) {
			case int64:
				curBatch.Num = &v
			case string:
				curBatch.Str = v
			}
		} else {
			sqlOffset += fetched
		}
	}

	more := len(collected) > lq.Limit
	if more {
		collected = collected[:lq.Limit]
	}
	pageWorks := make([]db.Work, len(collected))
	pageStates := make([]workUserRow, len(collected))
	for i := range collected {
		pageWorks[i] = collected[i].work
		pageStates[i] = collected[i].state
	}
	items, err := s.hydrateWorks(ctx, userID, pageWorks, pageStates, lq.Format, "", false)
	if err != nil {
		return model.BookPage{}, err
	}
	for i := range items {
		attachRelevanceScore(&items[i], collected[i].detail)
	}
	outTotal := sqlTotal
	if !more && !budgetExhausted && cur.Offset == 0 && !keyset {
		outTotal = len(items)
	}
	out := model.BookPage{Items: items, Total: outTotal}
	if more && len(pageWorks) > 0 {
		last := pageWorks[len(pageWorks)-1]
		lastState := pageStates[len(pageStates)-1]
		next := cursor{Sort: lq.Sort, Desc: lq.Desc, WorkID: last.ID}
		switch v := key.value(&last, lastState).(type) {
		case int64:
			next.Num = &v
		case string:
			next.Str = v
		}
		out.NextCursor = new(next.encode())
	} else if budgetExhausted && hasLastScanned {
		next := cursor{Sort: lq.Sort, Desc: lq.Desc, WorkID: lastScanned.ID}
		switch v := key.value(&lastScanned, lastScannedState).(type) {
		case int64:
			next.Num = &v
		case string:
			next.Str = v
		}
		out.NextCursor = new(next.encode())
	}
	return out, nil
}

func workAfterKeysetCursor(w *db.Work, u workUserRow, sort string, desc bool, cur cursor) bool {
	var cmpVal int
	switch sort {
	case "added":
		var num int64
		if cur.Num != nil {
			num = *cur.Num
		}
		if w.CreatedAt < num {
			cmpVal = -1
		} else if w.CreatedAt > num {
			cmpVal = 1
		}
	case "updated":
		var num int64
		if cur.Num != nil {
			num = *cur.Num
		}
		if w.UpdatedAt < num {
			cmpVal = -1
		} else if w.UpdatedAt > num {
			cmpVal = 1
		}
	case "lastRead":
		var num int64
		if cur.Num != nil {
			num = *cur.Num
		}
		lr := msPtr(u.lastReadAt)
		if lr < num {
			cmpVal = -1
		} else if lr > num {
			cmpVal = 1
		}
	case "title":
		cmpVal = compareASCIIFold(w.Title, cur.Str)
	case "author":
		cmpVal = compareASCIIFold(w.Authors, cur.Str)
	}
	if cmpVal == 0 {
		cmpVal = strings.Compare(w.ID, cur.WorkID)
	}
	if desc {
		return cmpVal < 0
	}
	return cmpVal > 0
}

func compareASCIIFold(a, b string) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca < cb {
			return -1
		}
		if ca > cb {
			return 1
		}
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

// count counts matching works without unnecessary joins:
//   - shelf/status filter with no library filter scans the covering partial index on `user_work_states` directly;
//   - library filters alone count `works` directly;
//   - only "unshelved" requires the LEFT JOIN.
func (s *Service) count(ctx context.Context, userID string, lib, user *filter, unshelved bool) (int, error) {
	// F-16/F-35: exact totals are cached per (filter, data_version) and coalesced,
	// so paging through a search does not re-scan LIKE predicates for COUNT each page.
	version, ok := s.cacheVersion(ctx)
	if !ok {
		return s.countUncached(ctx, userID, lib, user, unshelved)
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s|%v|%q|%q|", userID, unshelved, lib.where, user.where)
	hashQueryArgs(h, lib.args)
	hashQueryArgs(h, user.args)
	key := hex.EncodeToString(h.Sum(nil))
	now := time.Now()
	s.cache.mu.Lock()
	if entry, hit := s.cache.counts[key]; hit && entry.version == version && now.Before(entry.expires) {
		s.cache.mu.Unlock()
		return entry.n, nil
	}
	s.cache.mu.Unlock()
	val, err := s.doFlight(ctx, "count:"+key+":"+itoa(version), func(loadCtx context.Context) (any, error) {
		n, err := s.countUncached(loadCtx, userID, lib, user, unshelved)
		if err != nil {
			return nil, err
		}
		s.cache.mu.Lock()
		if s.cache.counts == nil {
			s.cache.counts = make(map[string]countCacheEntry)
		}
		if len(s.cache.counts) >= 256 {
			for k, entry := range s.cache.counts {
				if !now.Before(entry.expires) || entry.version != version {
					delete(s.cache.counts, k)
				}
			}
			if len(s.cache.counts) >= 256 {
				clear(s.cache.counts)
			}
		}
		s.cache.counts[key] = countCacheEntry{version: version, expires: time.Now().Add(cacheTTL), n: n}
		s.cache.mu.Unlock()
		return n, nil
	})
	if err != nil {
		return 0, err
	}
	return val.(int), nil
}

// hashQueryArgs serialises query arguments with type and length prefixes so
// slice joins cannot collide (e.g. ["a b","c"] vs ["a","b c"]).
func hashQueryArgs(h interface{ Write([]byte) (int, error) }, args []any) {
	_, _ = h.Write([]byte(fmt.Sprintf("%d|", len(args))))
	for _, a := range args {
		v := fmt.Sprint(a)
		_, _ = h.Write([]byte(fmt.Sprintf("%T|%d|", a, len(v))))
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte{0})
	}
}

func (s *Service) countUncached(ctx context.Context, userID string, lib, user *filter, unshelved bool) (int, error) {
	var n int
	switch {
	case unshelved:
		args := append(append([]any{userID}, lib.args...), user.args...)
		conds := append(append([]string{}, lib.where...), user.where...)
		err := s.st.R.QueryRowContext(ctx, `SELECT COUNT(*)`+workUserJoin+` WHERE `+strings.Join(conds, " AND "), args...).Scan(&n)
		return n, err
	case len(user.where) > 0 && len(lib.where) == 0:
		args := append([]any{userID}, user.args...)
		err := s.st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_work_states u WHERE u.user_id = ?`+user.and(), args...).Scan(&n)
		return n, err
	case len(user.where) > 0:
		args := append(append([]any{userID}, user.args...), lib.args...)
		err := s.st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_work_states u JOIN works w ON w.id = u.work_id
			WHERE u.user_id = ?`+user.and()+lib.and(), args...).Scan(&n)
		return n, err
	}
	where := ""
	if len(lib.where) > 0 {
		where = " WHERE " + strings.Join(lib.where, " AND ")
	}
	err := s.st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM works w`+where, lib.args...).Scan(&n)
	return n, err
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// NormalizeShelf trims a shelf path and collapses empty segments: " a//b/ " -> "a/b".
func NormalizeShelf(p string) string { return store.NormalizeShelf(p) }

// GroupID is Readest's group id for a shelf path: md5Fingerprint (first 7 hex characters of the MD5).
func GroupID(path string) string { return md5Hex(path)[:7] }

// SetState changes a user's shelf and/or reading status on the work owning hash ([R1-6], [R2-1], Red-Team #6):
//   - Activating (`shelf != ""` or `readingStatus != ""`):
//   - When `ReadestCanOpen(lb.Format)` is true, guarantees `(userID, hash)` itself is a live row in `books`
//     (materializing or reviving it cleanly) and runs `SyncWorkStateTx` to synchronize sibling live rows;
//   - When `lb.Format == "CBR"`, returns 409 for pure-CBR works, or updates existing live rows / materializes
//     the best Readest-openable sibling file on mixed works (never inserting CBR into `books`).
//   - Clearing (`!activating`):
//   - Never early-returns on a single missing `hash`: clears the requested field(s) across ALL live `books`
//     rows of `(userID, w.ID)` with monotonic `clock = max(now, prev_clock + 1)` and runs `SyncWorkStateTx`.
func (s *Service) SetState(ctx context.Context, userID, hash string, shelf *string, shelfSet bool, status *string, statusSet bool) (model.Book, error) {
	if !shelfSet && !statusSet {
		return model.Book{}, apperr.BadRequest("nothing to update")
	}
	wantShelf := ""
	if shelfSet && shelf != nil {
		wantShelf = NormalizeShelf(*shelf)
	}
	wantStatus := ""
	if statusSet && status != nil {
		wantStatus = strings.TrimSpace(*status)
	}
	activating := (shelfSet && wantShelf != "") || (statusSet && wantStatus != "")
	now := time.Now().UnixMilli()

	err := s.st.Tx(ctx, func(q *db.Queries) error {
		lb, w, err := workByHashInTx(ctx, q, hash)
		if err != nil {
			return err
		}
		workFiles, err := q.ListLibraryBooksByWork(ctx, w.ID)
		if err != nil {
			return err
		}
		bestReadest := PickBestReadestFile(workFiles, w.PinnedHash)
		if !ReadestCanOpen(lb.Format) && bestReadest == nil {
			return apperr.Conflict(lb.Format + " books have no shelf or reading status: Readest cannot open them")
		}

		liveRows, err := q.LiveUserWorkFiles(ctx, db.LiveUserWorkFilesParams{
			UserID:  userID,
			WorkIds: []string{w.ID},
		})
		if err != nil {
			return err
		}

		if !activating {
			if len(liveRows) == 0 {
				return nil
			}
			gClock := maxGroupClock(now, liveRows)
			sClock := maxStatusClock(now, liveRows)
			if shelfSet {
				items := make([]bookGroupBatchItem, 0, len(liveRows))
				for i := range liveRows {
					items = append(items, bookGroupBatchItem{
						BookHash: liveRows[i].Book.BookHash,
						Clock:    gClock,
					})
				}
				if err := batchSetBookGroup(ctx, q, userID, items, now); err != nil {
					return err
				}
			}
			if statusSet {
				items := make([]bookStatusBatchItem, 0, len(liveRows))
				for i := range liveRows {
					items = append(items, bookStatusBatchItem{
						BookHash: liveRows[i].Book.BookHash,
						Clock:    sClock,
					})
				}
				if err := batchSetBookReadingStatus(ctx, q, userID, items, now); err != nil {
					return err
				}
			}
			return SyncWorkStateTx(ctx, q, userID, w.ID, now)
		}

		// Activating path: determine target physical file to ensure in `books`.
		targetLB := lb
		if !ReadestCanOpen(lb.Format) {
			if len(liveRows) > 0 {
				// Update existing live rows without materializing another file when user tapped a CBR sibling.
				targetLB = db.LibraryBook{Hash: liveRows[0].Book.BookHash, Format: liveRows[0].Book.Format}
			} else {
				targetLB = *bestReadest
			}
		}

		var uwsPtr *db.UserWorkState
		if uws, uerr := q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: userID, WorkID: w.ID}); uerr == nil {
			uwsPtr = &uws
		} else if !store.IsNotFound(uerr) {
			return uerr
		}

		return materializeUserWorkBookTx(ctx, q, &w, &targetLB, liveRows, uwsPtr, userID, stateMutation{
			shelfSet:     shelfSet,
			wantShelf:    wantShelf,
			statusSet:    statusSet,
			wantStatus:   wantStatus,
			convergeWork: true,
		}, now)
	})
	if err != nil {
		return model.Book{}, err
	}
	return s.GetByHash(ctx, userID, hash)
}

func applyExplicitStateToRow(row *db.Book, shelfSet bool, wantShelf string, gClock int64, statusSet bool, wantStatus string, sClock int64) {
	if shelfSet {
		if wantShelf != "" {
			row.GroupID, row.GroupName = new(GroupID(wantShelf)), new(wantShelf)
		} else {
			row.GroupID, row.GroupName = nil, nil
		}
		row.GroupUpdatedAt = &gClock
	}
	if statusSet {
		if wantStatus != "" {
			row.ReadingStatus = &wantStatus
		} else {
			row.ReadingStatus = nil
		}
		row.ReadingStatusUpdatedAt = &sClock
	}
}

func maxGroupClock(now int64, liveRows []db.LiveUserWorkFilesRow) int64 {
	c := now
	for i := range liveRows {
		if prev := msPtr(liveRows[i].Book.GroupUpdatedAt); prev >= c {
			c = prev + 1
		}
	}
	return c
}

func maxStatusClock(now int64, liveRows []db.LiveUserWorkFilesRow) int64 {
	c := now
	for i := range liveRows {
		if prev := msPtr(liveRows[i].Book.ReadingStatusUpdatedAt); prev >= c {
			c = prev + 1
		}
	}
	return c
}

// EnsureUserBook ensures the calling user has an active Readest `books` row for hash when materialize
// is true and Readest can open the format (CBR is skipped). Missing rows are inserted inheriting current
// work state when shelf/status are omitted, tombstones are revived cleanly, and `SyncWorkStateTx` converges.
func (s *Service) EnsureUserBook(ctx context.Context, userID, hash, shelf, readingStatus string, materialize bool) (model.Book, error) {
	unlock := s.lock(hash)
	defer unlock()
	pair, err := s.st.Q.GetLibraryBookWithWork(ctx, hash)
	if store.IsNotFound(err) {
		return model.Book{}, apperr.NotFound("no such book")
	}
	if err != nil {
		return model.Book{}, err
	}
	if !ReadestCanOpen(pair.LibraryBook.Format) || !materialize {
		return s.GetByHash(ctx, userID, hash)
	}
	now := time.Now().UnixMilli()
	if err := s.st.Tx(ctx, func(q *db.Queries) error {
		latest, err := q.GetLibraryBookWithWork(ctx, hash)
		if store.IsNotFound(err) {
			return apperr.NotFound("no such book")
		}
		if err != nil {
			return err
		}
		return ensureUserBookTx(ctx, q, &latest.Work, &latest.LibraryBook, userID, shelf, readingStatus, now)
	}); err != nil {
		return model.Book{}, err
	}
	return s.GetByHash(ctx, userID, hash)
}

func ensureUserBookTx(ctx context.Context, q *db.Queries, w *db.Work, lb *db.LibraryBook, userID, shelf, readingStatus string, now int64) error {
	if !ReadestCanOpen(lb.Format) {
		return nil
	}
	wantShelf := NormalizeShelf(shelf)
	wantStatus := strings.TrimSpace(readingStatus)

	liveRows, err := q.LiveUserWorkFiles(ctx, db.LiveUserWorkFilesParams{
		UserID:  userID,
		WorkIds: []string{w.ID},
	})
	if err != nil {
		return err
	}
	var uwsPtr *db.UserWorkState
	if uws, uerr := q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: userID, WorkID: w.ID}); uerr == nil {
		uwsPtr = &uws
	} else if !store.IsNotFound(uerr) {
		return uerr
	}

	return materializeUserWorkBookTx(ctx, q, w, lb, liveRows, uwsPtr, userID, stateMutation{
		shelfSet:     wantShelf != "",
		wantShelf:    wantShelf,
		statusSet:    wantStatus != "",
		wantStatus:   wantStatus,
		convergeWork: true,
	}, now)
}

func msPtr(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

const maxShelfPathBytes = 512

func shelfMatchesPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func normalizeHiddenPaths(raw []string) []string {
	if len(raw) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		norm := NormalizeShelf(p)
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out
}

func shelfVisibility(path string, directHidden map[string]bool) (hidden, hiddenDirectly bool) {
	if len(directHidden) == 0 {
		return false, false
	}
	if directHidden[path] {
		return true, true
	}
	for i := 0; i < len(path); i++ {
		if path[i] == '/' && directHidden[path[:i]] {
			return true, false
		}
	}
	return false, false
}

// HiddenShelves returns the sorted list of normalized shelf paths directly hidden by userID.
func (s *Service) HiddenShelves(ctx context.Context, userID string) ([]string, error) {
	if userID == "" {
		return []string{}, nil
	}
	raw, err := s.st.Q.ListUserHiddenShelves(ctx, userID)
	if err != nil {
		return nil, err
	}
	return normalizeHiddenPaths(raw), nil
}

// SetShelfVisibility marks the normalized shelf path as hidden or visible for userID.
// Idempotent: returns the normalized path and the updated sorted list of directly hidden paths.
func (s *Service) SetShelfVisibility(ctx context.Context, userID, rawPath string, hidden bool) (string, []string, error) {
	norm := NormalizeShelf(rawPath)
	if norm == "" {
		return "", nil, apperr.BadRequest("path is empty")
	}
	if hidden && len(norm) > maxShelfPathBytes {
		return "", nil, apperr.BadRequest("path is too long")
	}
	now := time.Now().UnixMilli()
	var paths []string
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		if hidden {
			if err := q.UpsertUserHiddenShelf(ctx, db.UpsertUserHiddenShelfParams{
				UserID:    userID,
				Path:      norm,
				UpdatedAt: now,
			}); err != nil {
				return err
			}
		} else {
			if err := q.DeleteUserHiddenShelf(ctx, db.DeleteUserHiddenShelfParams{
				UserID: userID,
				Path:   norm,
			}); err != nil {
				return err
			}
		}
		raw, err := q.ListUserHiddenShelves(ctx, userID)
		if err != nil {
			return err
		}
		paths = normalizeHiddenPaths(raw)
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	return norm, paths, nil
}

// Shelves lists the user's shelf tree, flattened, with every intermediate path present.
// Counts are work counts (`user_work_states`), matching `BookPage.total` on shelf filters.
func (s *Service) Shelves(ctx context.Context, userID string) ([]model.ShelfNode, error) {
	nodes, _, err := s.ShelvesWithHidden(ctx, userID)
	return nodes, err
}

// ShelvesWithHidden lists the user's shelf tree alongside the sorted list of directly hidden paths,
// populating each node's effective Hidden (via prefix inheritance) and HiddenDirectly flags.
func (s *Service) ShelvesWithHidden(ctx context.Context, userID string) ([]model.ShelfNode, []string, error) {
	hiddenPaths, err := s.HiddenShelves(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	directHidden := make(map[string]bool, len(hiddenPaths))
	for _, p := range hiddenPaths {
		directHidden[p] = true
	}

	rows, err := s.st.R.QueryContext(ctx, `SELECT group_name, COUNT(*) FROM user_work_states
		WHERE user_id = ? AND group_name != ''
		GROUP BY group_name`, userID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	direct := map[string]int{}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			return nil, nil, err
		}
		if norm := NormalizeShelf(name); norm != "" {
			direct[norm] += n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	total := map[string]int{}
	for path, n := range direct {
		segs := strings.Split(path, "/")
		for i := range segs {
			total[strings.Join(segs[:i+1], "/")] += n
		}
	}
	out := make([]model.ShelfNode, 0, len(total))
	for path, t := range total {
		segs := strings.Split(path, "/")
		hidden, hiddenDirectly := shelfVisibility(path, directHidden)
		out = append(out, model.ShelfNode{
			Path:           path,
			Name:           segs[len(segs)-1],
			Depth:          len(segs) - 1,
			Count:          direct[path],
			TotalCount:     t,
			Hidden:         hidden,
			HiddenDirectly: hiddenDirectly,
		})
	}
	slices.SortFunc(out, func(a, b model.ShelfNode) int { return strings.Compare(a.Path, b.Path) })
	return out, hiddenPaths, nil
}

// RenameShelf moves a shelf and its sub-shelves; an empty target unshelves the works.
// Uses monotonic clocks `max(now, prev_clock + 1)`, converges `user_work_states` via `SyncWorkStateTx`,
// migrates/cleans matching `user_hidden_shelves` rows in the same transaction,
// and returns the number of moved works ([R2-1], #10).
func (s *Service) RenameShelf(ctx context.Context, userID, from, to string) (int, error) {
	from, to = NormalizeShelf(from), NormalizeShelf(to)
	if from == "" {
		return 0, apperr.BadRequest("from is empty")
	}
	if len(to) > maxShelfPathBytes {
		return 0, apperr.BadRequest("path is too long")
	}
	if to != "" && (to == from || strings.HasPrefix(to, from+"/")) {
		if to == from {
			return 0, nil
		}
		return 0, apperr.BadRequest("cannot move a shelf into itself")
	}
	movedWorks := map[string]bool{}
	now := time.Now().UnixMilli()
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		rawNames, err := q.DistinctUserShelves(ctx, userID)
		if err != nil {
			return err
		}
		var matched []*string
		prefix := from + "/"
		for _, raw := range rawNames {
			if raw == nil {
				continue
			}
			norm := NormalizeShelf(*raw)
			if norm == from || strings.HasPrefix(norm, prefix) {
				if to != "" {
					if target := to + strings.TrimPrefix(norm, from); len(target) > maxShelfPathBytes {
						return apperr.BadRequest("path is too long")
					}
				}
				matched = append(matched, raw)
			}
		}
		hiddenPaths, err := q.ListUserHiddenShelves(ctx, userID)
		if err != nil {
			return err
		}
		var toDelete, toUpsert []string
		for _, raw := range hiddenPaths {
			norm := NormalizeShelf(raw)
			if !shelfMatchesPrefix(norm, from) {
				continue
			}
			toDelete = append(toDelete, raw)
			if to != "" {
				newPath := to + strings.TrimPrefix(norm, from)
				if len(newPath) > maxShelfPathBytes {
					return apperr.BadRequest("path is too long")
				}
				toUpsert = append(toUpsert, newPath)
			}
		}
		var touchedWorkOrder []string
		groupItems := make([]bookGroupBatchItem, 0, len(matched))
		const batch = 500
		for start := 0; start < len(matched); start += batch {
			rows, err := q.BooksByGroupNames(ctx, db.BooksByGroupNamesParams{
				UserID: userID,
				Names:  matched[start:min(start+batch, len(matched))],
			})
			if err != nil {
				return err
			}
			for _, r := range rows {
				target := ""
				if to != "" {
					target = to + strings.TrimPrefix(NormalizeShelf(*r.GroupName), from)
					if len(target) > maxShelfPathBytes {
						return apperr.BadRequest("path is too long")
					}
				}
				clock := max(now, msPtr(r.GroupUpdatedAt)+1)
				item := bookGroupBatchItem{BookHash: r.BookHash, Clock: clock}
				if target != "" {
					item.GroupID, item.GroupName = new(GroupID(target)), new(target)
				}
				groupItems = append(groupItems, item)
				if r.WorkID != "" && !movedWorks[r.WorkID] {
					movedWorks[r.WorkID] = true
					touchedWorkOrder = append(touchedWorkOrder, r.WorkID)
				}
			}
		}
		if err := batchSetBookGroup(ctx, q, userID, groupItems, now); err != nil {
			return err
		}
		if err := SyncWorkStatesTx(ctx, q, userID, touchedWorkOrder, now); err != nil {
			return err
		}
		for _, oldPath := range toDelete {
			if err := q.DeleteUserHiddenShelf(ctx, db.DeleteUserHiddenShelfParams{
				UserID: userID,
				Path:   oldPath,
			}); err != nil {
				return err
			}
		}
		for _, newPath := range toUpsert {
			if err := q.UpsertUserHiddenShelf(ctx, db.UpsertUserHiddenShelfParams{
				UserID:    userID,
				Path:      newPath,
				UpdatedAt: now,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return len(movedWorks), err
}

// Tags counts works per library tag, cached briefly and invalidated by SQLite data_version.
func (s *Service) Tags(ctx context.Context) ([]model.TagCount, error) {
	version, ok := s.cacheVersion(ctx)
	if !ok {
		return s.loadTags(ctx)
	}
	now := time.Now()
	s.cache.mu.Lock()
	if entry := s.cache.tags; entry != nil && entry.version == version && now.Before(entry.expires) {
		tags := cloneTags(entry.tags)
		s.cache.mu.Unlock()
		return tags, nil
	}
	s.cache.mu.Unlock()

	val, err := s.doFlight(ctx, "tags:"+itoa(version), func(loadCtx context.Context) (any, error) {
		tags, err := s.loadTags(loadCtx)
		if err != nil {
			return nil, err
		}
		s.cache.mu.Lock()
		s.cache.tags = &tagsCacheEntry{version: version, expires: time.Now().Add(cacheTTL), tags: cloneTags(tags)}
		s.cache.mu.Unlock()
		return tags, nil
	})
	if err != nil {
		return nil, err
	}
	return cloneTags(val.([]model.TagCount)), nil
}

func (s *Service) loadTags(ctx context.Context) ([]model.TagCount, error) {
	rows, err := s.st.R.QueryContext(ctx, `SELECT j.value, COUNT(*) FROM works w, json_each(w.tags) j
		WHERE j.type = 'text' AND j.value IS NOT NULL AND TRIM(j.value) <> ''
		GROUP BY j.value ORDER BY j.value`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.TagCount{}
	for rows.Next() {
		var t model.TagCount
		if err := rows.Scan(&t.Name, &t.Count); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func workBibliographicMetadata(w *db.Work) (Metadata, bool) {
	return Metadata{
		Title:       w.Title,
		Authors:     decodeList(w.Authors),
		ISBN:        w.Isbn,
		Language:    w.Language,
		WorkType:    model.WorkType(w.WorkType),
		Description: w.Description,
		Publisher:   w.Publisher,
	}, w.CoverFile != ""
}

// Metadata returns the current bibliographic metadata of the work owning hash (and whether it has a cover).
func (s *Service) Metadata(ctx context.Context, hash string) (Metadata, bool, error) {
	pair, err := s.st.Q.GetLibraryBookWithWork(ctx, hash)
	if store.IsNotFound(err) {
		return Metadata{}, false, apperr.NotFound("no such book")
	}
	if err != nil {
		return Metadata{}, false, err
	}
	md, hasCov := workBibliographicMetadata(&pair.Work)
	return md, hasCov, nil
}

// WorkMetadata returns the current bibliographic metadata of workID (used by background scrape worker).
func (s *Service) WorkMetadata(ctx context.Context, workID string) (Metadata, bool, error) {
	if !IsWorkID(workID) {
		return Metadata{}, false, apperr.NotFound("no such work")
	}
	w, err := s.st.Q.GetWork(ctx, workID)
	if store.IsNotFound(err) {
		return Metadata{}, false, apperr.NotFound("no such work")
	}
	if err != nil {
		return Metadata{}, false, err
	}
	md, hasCov := workBibliographicMetadata(&w)
	return md, hasCov, nil
}
