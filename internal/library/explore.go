package library

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"bookroom/internal/apperr"
	"bookroom/internal/model"
	"bookroom/internal/searchrank"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

const (
	// LibrarySourceID is the canonical sub-source ID for BookRoom's primary shared library.
	LibrarySourceID = "library"
	// LibrarySourceName is the display name for BookRoom's primary shared library.
	LibrarySourceName = "BookRoom Library"
	// LibrarySourceGroup is the group label for BookRoom's primary shared library.
	LibrarySourceGroup = "Library"

	maxExploreKindItems   = 12
	maxRelevanceCandidate = 2000
	maxKindIDLen          = 512
)

func queryHasSearchSignal(rawQuery string) bool {
	if searchrank.NormalizeTitleForMatch(rawQuery) != "" {
		return true
	}
	_, ok := searchrank.NormalizeISBN(rawQuery)
	return ok
}

func appendTokenMatchClause(lib *filter, tok string) {
	like := "%" + escapeLike(tok) + "%"
	parts := []string{
		`w.title LIKE ? ESCAPE '\'`,
		`w.authors LIKE ? ESCAPE '\'`,
		`w.series LIKE ? ESCAPE '\'`,
		`w.tags LIKE ? ESCAPE '\'`,
	}
	args := []any{like, like, like, like}
	if isbn13, ok := searchrank.NormalizeISBN(tok); ok {
		parts = append(parts, `w.isbn = ?`)
		args = append(args, isbn13)
	}
	if folded := searchrank.NormalizeTitleForMatch(tok); folded != "" && folded != strings.ToLower(tok) {
		flike := "%" + escapeLike(folded) + "%"
		parts = append(parts,
			`w.title LIKE ? ESCAPE '\'`,
			`w.authors LIKE ? ESCAPE '\'`,
			`w.series LIKE ? ESCAPE '\'`,
			`w.tags LIKE ? ESCAPE '\'`,
		)
		args = append(args, flike, flike, flike, flike)
	}
	lib.add("("+strings.Join(parts, " OR ")+")", args...)
}

func buildListFilters(lq ListQuery) (lib filter, user filter, unshelved bool) {
	if q := strings.TrimSpace(lq.Q); q != "" {
		// F-16: bound LIKE expansion — at most 8 tokens (longest first, most selective),
		// dropping 1-char ASCII tokens in multi-token queries (near-zero selectivity).
		tokens := boundedSearchTokens(q)
		q = strings.Join(tokens, " ")
		if lq.precisionEnabled() && len(tokens) > 1 {
			sorted := slices.Clone(tokens)
			slices.SortFunc(sorted, func(a, b string) int {
				return cmp.Compare(len(b), len(a))
			})
			for _, tok := range sorted {
				appendTokenMatchClause(&lib, tok)
			}
		} else {
			appendTokenMatchClause(&lib, q)
		}
	}
	var tags []string
	seenTag := map[string]bool{}
	addTag := func(t string) {
		if t != "" && !seenTag[t] {
			seenTag[t] = true
			tags = append(tags, t)
		}
	}
	addTag(lq.Tag)
	for _, t := range lq.Tags {
		if len(tags) >= 32 {
			break
		}
		addTag(t)
	}
	for _, t := range tags {
		// instr on the JSON text is a cheap prefilter; json_each makes the match exact.
		tagJSON, _ := json.Marshal(t)
		lib.add("instr(w.tags, ?) > 0 AND EXISTS (SELECT 1 FROM json_each(w.tags) WHERE value = ?)", string(tagJSON), t)
	}
	if lq.Format == string(model.BookFormatLEGADOAUDIO) {
		lib.add("w.work_type = ?", string(model.WorkTypeAudiobook))
	} else if lq.Format != "" {
		lib.add("w.id IN (SELECT lb.work_id FROM library_books lb WHERE lb.format = ? AND lb.superseded_at IS NULL)", lq.Format)
	}
	if lq.WorkType != "" {
		lib.add("w.work_type = ?", lq.WorkType)
	}
	if lq.ExcludeWorkType != "" {
		lib.add("w.work_type != ?", lq.ExcludeWorkType)
	}
	if lq.Shelf != nil {
		switch shelf := NormalizeShelf(*lq.Shelf); {
		case shelf == "":
			unshelved = true
			user.add("(u.group_name IS NULL OR u.group_name = '')")
		case lq.Recursive:
			// '0' follows '/' in byte order, so the range holds exactly the paths below shelf.
			// Explicit `u.group_name != ''` lets SQLite prove that the covering partial index
			// `user_work_states_shelf WHERE group_name != ''` satisfies the query without scanning `u`.
			user.add("u.group_name != '' AND (u.group_name = ? OR (u.group_name >= ? AND u.group_name < ?))", shelf, shelf+"/", shelf+"0")
		default:
			user.add("u.group_name != '' AND u.group_name = ?", shelf)
		}
	}
	if lq.Status != "" {
		user.add("u.reading_status != '' AND u.reading_status = ?", lq.Status)
	}
	return lib, user, unshelved
}

const maxSearchTokens = 8

func boundedSearchTokens(q string) []string {
	tokens := strings.Fields(q)
	if len(tokens) > 1 {
		kept := tokens[:0]
		for _, tok := range tokens {
			if len(tok) == 1 && tok[0] < 0x80 {
				continue
			}
			kept = append(kept, tok)
		}
		if len(kept) > 0 {
			tokens = kept
		}
	}
	if len(tokens) > maxSearchTokens {
		sorted := slices.Clone(tokens)
		slices.SortFunc(sorted, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
		tokens = sorted[:maxSearchTokens]
	}
	return tokens
}

// boundedSearchQuery applies the same token cap and 1-char ASCII drop as buildListFilters so
// searchrank.PrepareQuery scores the exact same bounded token set used by SQL LIKE prefiltering.
// Single-token queries avoid extra allocations on the hot listRelevance path.
func boundedSearchQuery(raw string) string {
	q := strings.TrimSpace(raw)
	if q == "" || !strings.ContainsAny(q, " \t\n\r\f\v") {
		return q
	}
	return strings.Join(boundedSearchTokens(q), " ")
}

func buildRelevancePreFilterArms(rawQuery string) []filter {
	q := strings.TrimSpace(rawQuery)
	if q == "" {
		return nil
	}
	var arms []filter
	addArm := func(cond string, args ...any) {
		var f filter
		f.add(cond, args...)
		arms = append(arms, f)
	}

	if isbn13, ok := searchrank.NormalizeISBN(q); ok {
		addArm(`(w.isbn != '' AND w.isbn = ?)`, isbn13)
	}
	nt := store.NormWorkTitle(q)
	if nt != "" {
		addArm(`(w.norm_title != '' AND w.norm_title = ?)`, nt)
	}
	na := store.NormWorkAuthor(q)
	if na != "" {
		addArm(`(w.norm_author != '' AND w.norm_author = ?)`, na)
	}
	addArm(`w.title = ? COLLATE NOCASE`, q)

	ft := searchrank.NormalizeTitleForMatch(q)
	if ft != "" && ft != strings.ToLower(q) {
		if ft != nt {
			addArm(`(w.norm_title != '' AND w.norm_title = ?)`, ft)
		}
		addArm(`w.title = ? COLLATE NOCASE`, ft)
	}
	if fa := searchrank.NormalizeAuthorForMatch([]string{q}); fa != "" && fa != na && fa != strings.ToLower(q) {
		addArm(`(w.norm_author != '' AND w.norm_author = ?)`, fa)
	}

	addArm(`(w.title COLLATE NOCASE >= ? AND w.title COLLATE NOCASE < ?)`, q, q+"\U0010ffff")
	if ft != "" && ft != strings.ToLower(q) {
		addArm(`(w.title COLLATE NOCASE >= ? AND w.title COLLATE NOCASE < ?)`, ft, ft+"\U0010ffff")
	}
	return arms
}

// relevanceCandSelectCols projects strictly the columns required by candidateRelevance
// plus w.id and w.created_at for deduplication and deterministic tie-breaking, deferring full
// work + user_work_states hydration until after pagination selects the final <= 50 winners.
const relevanceCandSelectCols = `w.id, w.title, w.authors, w.series, w.description, w.isbn, w.tags, (w.cover_file != ''), w.created_at`

type relevanceCandRow struct {
	id          string
	title       string
	authorsJSON string
	series      string
	description string
	isbn        string
	tagsJSON    string
	hasCover    bool
	createdAt   int64
}

func (s *Service) scanRelevanceCandRows(ctx context.Context, query string, args []any, capHint int) ([]relevanceCandRow, error) {
	rows, err := s.st.QueryRead(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cands := make([]relevanceCandRow, 0, capHint)
	for rows.Next() {
		var r relevanceCandRow
		if err := rows.Scan(
			&r.id, &r.title, &r.authorsJSON, &r.series, &r.description,
			&r.isbn, &r.tagsJSON, &r.hasCover, &r.createdAt,
		); err != nil {
			return nil, err
		}
		cands = append(cands, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return cands, nil
}

func (s *Service) loadWorksWithStateOrdered(ctx context.Context, userID string, workIDs []string) ([]db.Work, []workUserRow, error) {
	if len(workIDs) == 0 {
		return nil, nil, nil
	}
	byIDWork := make(map[string]db.Work, len(workIDs))
	byIDState := make(map[string]workUserRow, len(workIDs))
	const batch = 500
	for i := 0; i < len(workIDs); i += batch {
		chunk := workIDs[i:min(i+batch, len(workIDs))]
		// F-43: pad IN arity to a power-of-two bucket (repeating the last id is a
		// no-op for IN) so the prepared-statement cache sees O(log n) SQL shapes.
		arity := 1
		for arity < len(chunk) {
			arity *= 2
		}
		placeholders := strings.Repeat("?,", arity)
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, 1+arity)
		args = append(args, userID)
		for i := range arity {
			args = append(args, chunk[min(i, len(chunk)-1)])
		}
		query := `SELECT ` + workUserSelectCols + workUserJoin + ` WHERE w.id IN (` + placeholders + `)`
		rows, err := s.st.QueryRead(ctx, query, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			w, u, err := scanWorkWithState(rows)
			if err != nil {
				rows.Close()
				return nil, nil, err
			}
			byIDWork[w.ID] = w
			byIDState[w.ID] = u
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, nil, err
		}
	}
	works := make([]db.Work, 0, len(workIDs))
	states := make([]workUserRow, 0, len(workIDs))
	for _, id := range workIDs {
		w, ok := byIDWork[id]
		if !ok {
			continue
		}
		works = append(works, w)
		states = append(states, byIDState[id])
	}
	return works, states, nil
}

func (s *Service) listRelevance(ctx context.Context, userID string, lq ListQuery) (model.BookPage, error) {
	cur, err := decodeCursor(lq.Cursor)
	if err != nil {
		return model.BookPage{}, err
	}
	if lq.Limit <= 0 || lq.Limit > 500 {
		lq.Limit = 50
	}
	if cur.WorkID != "" || (cur.Sort != "" && (cur.Sort != "relevance" || cur.Desc != lq.Desc)) {
		return model.BookPage{}, apperr.BadRequest("cursor belongs to another sort order")
	}
	if lq.Impossible || (lq.precisionEnabled() && !queryHasSearchSignal(lq.Q)) {
		return model.BookPage{Items: []model.Book{}, Total: 0}, nil
	}

	lib, user, unshelved := buildListFilters(lq)

	var fromJoin string
	var baseWhere []string
	var baseArgs []any
	switch {
	case len(user.where) == 0:
		// No user shelf/status filter: skip user_work_states LEFT JOIN until final page hydration.
		fromJoin = ` FROM works w`
		baseWhere = slices.Clone(lib.where)
		baseArgs = slices.Clone(lib.args)
	case unshelved:
		fromJoin = workUserJoin
		baseWhere = append(slices.Clone(lib.where), user.where...)
		baseArgs = make([]any, 0, 1+len(lib.args)+len(user.args))
		baseArgs = append(baseArgs, userID)
		baseArgs = append(baseArgs, lib.args...)
		baseArgs = append(baseArgs, user.args...)
	default:
		fromJoin = ` FROM works w JOIN user_work_states u ON u.user_id = ? AND u.work_id = w.id`
		baseWhere = append(slices.Clone(lib.where), user.where...)
		baseArgs = make([]any, 0, 1+len(lib.args)+len(user.args))
		baseArgs = append(baseArgs, userID)
		baseArgs = append(baseArgs, lib.args...)
		baseArgs = append(baseArgs, user.args...)
	}

	baseWhereSQL := ""
	if len(baseWhere) > 0 {
		baseWhereSQL = " WHERE " + strings.Join(baseWhere, " AND ")
	}

	// Single ordered probe scan up to maxRelevanceCandidate+1 returns:
	// 1. 0 rows -> instant empty return;
	// 2. <= 2000 rows -> complete candidate set in 1 SQL pass (no COUNT(*));
	// 3. 2001 rows -> probeRows[:2000] already holds the newest created_at DESC window,
	//    eliminating the duplicate fallback scan; prepend indexed exact/prefix UNION ALL hits.
	probeQuery := `SELECT ` + relevanceCandSelectCols + fromJoin + baseWhereSQL + ` ORDER BY w.created_at DESC, w.id DESC LIMIT ?`
	probeRows, err := s.scanRelevanceCandRows(ctx, probeQuery, append(slices.Clone(baseArgs), maxRelevanceCandidate+1), 64)
	if err != nil {
		return model.BookPage{}, err
	}
	if len(probeRows) == 0 {
		return model.BookPage{Items: []model.Book{}, Total: 0}, nil
	}

	candRows := probeRows
	if len(probeRows) > maxRelevanceCandidate {
		candRows = make([]relevanceCandRow, 0, maxRelevanceCandidate)
		seen := make(map[string]bool, maxRelevanceCandidate)
		appendUnique := func(rows []relevanceCandRow) {
			for i := range rows {
				if seen[rows[i].id] {
					continue
				}
				seen[rows[i].id] = true
				candRows = append(candRows, rows[i])
				if len(candRows) >= maxRelevanceCandidate {
					break
				}
			}
		}

		var unionParts []string
		var unionArgs []any
		for _, pf := range buildRelevancePreFilterArms(lq.Q) {
			pWhere := append(slices.Clone(baseWhere), pf.where...)
			// Unary '+' on ORDER BY columns prevents SQLite from choosing works_created full-index
			// scan instead of each arm's B-tree index (works_isbn / works_norm_* / works_title).
			unionParts = append(unionParts, `SELECT * FROM (SELECT `+relevanceCandSelectCols+fromJoin+
				` WHERE `+strings.Join(pWhere, " AND ")+` ORDER BY +w.created_at DESC, +w.id DESC LIMIT ?)`)
			unionArgs = append(unionArgs, baseArgs...)
			unionArgs = append(unionArgs, pf.args...)
			unionArgs = append(unionArgs, maxRelevanceCandidate)
		}
		if len(unionParts) > 0 {
			unionQuery := strings.Join(unionParts, ` UNION ALL `) + ` LIMIT ?`
			pr, err := s.scanRelevanceCandRows(ctx, unionQuery, append(unionArgs, maxRelevanceCandidate), 64)
			if err != nil {
				return model.BookPage{}, err
			}
			appendUnique(pr)
		}
		if len(candRows) < maxRelevanceCandidate {
			appendUnique(probeRows[:maxRelevanceCandidate])
		}
	}

	pq := searchrank.PrepareQuery(boundedSearchQuery(lq.Q))
	listCache := make(map[string][]string, 128)
	type scoredRow struct {
		id        string
		createdAt int64
		detail    searchrank.ScoreBreakdown
	}
	prec := lq.precisionEnabled()
	scored := make([]scoredRow, 0, len(candRows))
	for i := range candRows {
		r := &candRows[i]
		detail := searchrank.ScorePrepared(pq, relevanceCandFromFields(
			r.title, r.authorsJSON, r.series, r.description, r.isbn, r.tagsJSON, r.hasCover, listCache,
		))
		if prec && detail.Bucket == searchrank.BucketNone {
			continue
		}
		scored = append(scored, scoredRow{
			id:        r.id,
			createdAt: r.createdAt,
			detail:    detail,
		})
	}
	slices.SortStableFunc(scored, func(a, b scoredRow) int {
		if c := cmp.Compare(b.detail.Bucket, a.detail.Bucket); c != 0 {
			return c
		}
		if c := cmp.Compare(b.detail.Score, a.detail.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.createdAt, a.createdAt); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})

	total := len(scored)
	start := min(cur.Offset, total)
	end := min(start+lq.Limit, total)
	pageIDs := make([]string, 0, end-start)
	detailByID := make(map[string]searchrank.ScoreBreakdown, end-start)
	for i := start; i < end; i++ {
		pageIDs = append(pageIDs, scored[i].id)
		detailByID[scored[i].id] = scored[i].detail
	}
	if len(pageIDs) == 0 {
		return model.BookPage{Items: []model.Book{}, Total: total}, nil
	}

	pageWorks, pageStates, err := s.loadWorksWithStateOrdered(ctx, userID, pageIDs)
	if err != nil {
		return model.BookPage{}, err
	}
	items, err := s.hydrateWorks(ctx, userID, pageWorks, pageStates, lq.Format, "", false)
	if err != nil {
		return model.BookPage{}, err
	}
	for i := range items {
		if items[i].WorkId != nil {
			if detail, ok := detailByID[*items[i].WorkId]; ok {
				attachRelevanceScore(&items[i], detail)
			}
		}
	}
	out := model.BookPage{Items: items, Total: total}
	if end < total {
		out.NextCursor = new((cursor{Offset: end, Sort: "relevance", Desc: lq.Desc}).encode())
	}
	return out, nil
}

type scoredBook struct {
	book   model.Book
	detail searchrank.ScoreBreakdown
}

func attachRelevanceScore(b *model.Book, detail searchrank.ScoreBreakdown) {
	score := detail.Score
	b.Score = &score
	if detail.Bucket > 0 {
		tier := int(detail.Bucket)
		b.MatchTier = &tier
	}
}

func candidateDesc(series, description string) string {
	if series == "" {
		return description
	}
	if description == "" {
		return series
	}
	return series + "\n" + description
}

func relevanceCandFromFields(title, authorsJSON, series, description, isbn, tagsJSON string, hasCover bool, cache map[string][]string) searchrank.ScoreCandidate {
	return searchrank.ScoreCandidate{
		Title:       title,
		Authors:     decodeCachedList(cache, authorsJSON),
		ISBN:        isbn,
		Description: candidateDesc(series, description),
		Tags:        decodeCachedList(cache, tagsJSON),
		HasCover:    hasCover,
	}
}

func bookRelevanceCandidate(b model.Book) searchrank.ScoreCandidate {
	var desc string
	if b.Series != nil && *b.Series != "" {
		desc = *b.Series
	}
	if b.Description != nil && *b.Description != "" {
		if desc != "" {
			desc += "\n" + *b.Description
		} else {
			desc = *b.Description
		}
	}
	var isbn string
	if b.Isbn != nil {
		isbn = *b.Isbn
	}
	return searchrank.ScoreCandidate{
		Title:       b.Title,
		Authors:     b.Authors,
		ISBN:        isbn,
		Description: desc,
		Tags:        b.Tags,
		HasCover:    b.HasCover,
	}
}

func scoreFilterAndRankBooks(rawQuery string, books []model.Book, precision, sortByRelevance bool) []model.Book {
	if len(books) == 0 || strings.TrimSpace(rawQuery) == "" {
		return books
	}
	pq := searchrank.PrepareQuery(boundedSearchQuery(rawQuery))
	scored := make([]scoredBook, 0, len(books))
	for _, b := range books {
		detail := searchrank.ScorePrepared(pq, bookRelevanceCandidate(b))
		if precision && detail.Bucket == searchrank.BucketNone {
			continue
		}
		score := detail.Score
		b.Score = &score
		if detail.Bucket > 0 {
			tier := int(detail.Bucket)
			b.MatchTier = &tier
		}
		scored = append(scored, scoredBook{book: b, detail: detail})
	}
	if sortByRelevance {
		slices.SortStableFunc(scored, func(a, b scoredBook) int {
			if c := cmp.Compare(b.detail.Bucket, a.detail.Bucket); c != 0 {
				return c
			}
			if c := cmp.Compare(b.detail.Score, a.detail.Score); c != 0 {
				return c
			}
			if c := b.book.AddedAt.Compare(a.book.AddedAt); c != 0 {
				return c
			}
			var wa, wb string
			if a.book.WorkId != nil {
				wa = *a.book.WorkId
			}
			if b.book.WorkId != nil {
				wb = *b.book.WorkId
			}
			if c := cmp.Compare(wa, wb); c != 0 {
				return c
			}
			return cmp.Compare(a.book.Hash, b.book.Hash)
		})
	}
	out := make([]model.Book, len(scored))
	for i := range scored {
		out[i] = scored[i].book
	}
	return out
}

// ExploreFacets captures live library work counts used to populate explore kinds and filter groups.
type ExploreFacets struct {
	Shelves   []model.ShelfNode
	Tags      []model.TagCount
	Formats   map[string]int
	WorkTypes map[string]int
	Statuses  map[string]int
}

// ExploreFacets loads work-scoped shelves, tags, formats, reading statuses, and work types for userID.
// Results are cached briefly and invalidated immediately by SQLite's cross-connection data_version.
func (s *Service) ExploreFacets(ctx context.Context, userID string) (ExploreFacets, error) {
	version, ok := s.cacheVersion(ctx)
	if !ok {
		return s.loadExploreFacets(ctx, userID)
	}
	now := time.Now()
	s.cache.mu.Lock()
	if entry, ok := s.cache.facets[userID]; ok && entry.version == version && now.Before(entry.expires) {
		facets := cloneExploreFacets(entry.facets)
		s.cache.mu.Unlock()
		return facets, nil
	}
	s.cache.mu.Unlock()

	val, err := s.doFlight(ctx, "facets:"+userID+":"+itoa(version), func(loadCtx context.Context) (any, error) {
		facets, err := s.loadExploreFacets(loadCtx, userID)
		if err != nil {
			return nil, err
		}
		stored := cloneExploreFacets(facets)
		s.cache.mu.Lock()
		if s.cache.facets == nil {
			s.cache.facets = make(map[string]facetsCacheEntry)
		}
		if len(s.cache.facets) >= 256 {
			for k, entry := range s.cache.facets {
				if !now.Before(entry.expires) {
					delete(s.cache.facets, k)
				}
			}
			if len(s.cache.facets) >= 256 {
				clear(s.cache.facets)
			}
		}
		s.cache.facets[userID] = facetsCacheEntry{version: version, expires: time.Now().Add(cacheTTL), facets: stored}
		s.cache.mu.Unlock()
		return facets, nil
	})
	if err != nil {
		return ExploreFacets{}, err
	}
	return cloneExploreFacets(val.(ExploreFacets)), nil
}

func (s *Service) loadExploreFacets(ctx context.Context, userID string) (ExploreFacets, error) {
	// F-34: the five facet aggregates are independent; run them concurrently on the
	// read pool instead of serially (shelves + tags + 3 GROUP BYs).
	facets := ExploreFacets{
		Formats:   map[string]int{},
		WorkTypes: map[string]int{},
		Statuses:  map[string]int{},
	}
	var wg sync.WaitGroup
	errs := make([]error, 5)
	run := func(i int, fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = fn()
		}()
	}
	run(0, func() error {
		var err error
		facets.Shelves, err = s.Shelves(ctx, userID)
		return err
	})
	run(1, func() error {
		var err error
		facets.Tags, err = s.Tags(ctx)
		return err
	})
	countMap := func(query string, args []any, dst map[string]int) error {
		rows, err := s.st.R.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			var cnt int
			if err := rows.Scan(&k, &cnt); err != nil {
				return err
			}
			dst[k] += cnt
		}
		return rows.Err()
	}
	run(2, func() error {
		return countMap(`SELECT work_type, COUNT(*) FROM works GROUP BY work_type`, nil, facets.WorkTypes)
	})
	run(3, func() error {
		return countMap(`SELECT format, COUNT(DISTINCT work_id) FROM library_books WHERE superseded_at IS NULL GROUP BY format`, nil, facets.Formats)
	})
	run(4, func() error {
		if userID == "" {
			return nil
		}
		return countMap(`SELECT reading_status, COUNT(*) FROM user_work_states
			WHERE user_id = ? AND reading_status != ''
			GROUP BY reading_status`, []any{userID}, facets.Statuses)
	})
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return ExploreFacets{}, err
		}
	}
	return facets, nil
}

// ExploreCatalog builds the unified explore catalog response for the primary BookRoom library.
func (s *Service) ExploreCatalog(ctx context.Context, userID string) (model.ExploreCatalogResponse, error) {
	facets, err := s.ExploreFacets(ctx, userID)
	if err != nil {
		return model.ExploreCatalogResponse{}, err
	}
	kinds := BuildExploreKinds(facets)
	filters := BuildExploreFilters(facets)
	group := LibrarySourceGroup
	return model.ExploreCatalogResponse{
		ProtocolVersion: model.ProtocolVersion,
		Mode:            model.ExploreModeLibrary,
		Sources: []model.ExploreSource{
			{
				Id:       LibrarySourceID,
				Name:     LibrarySourceName,
				Group:    &group,
				Kind:     model.SubSourceKindLibrary,
				HasKinds: true,
				Kinds:    &kinds,
			},
		},
		Filters: &filters,
	}, nil
}

// ExploreKinds builds the primary library's explore kinds laid out via bookroom-sdk/explore.CalculateFlexRows.
func (s *Service) ExploreKinds(ctx context.Context, userID string) ([]model.ExploreKind, error) {
	facets, err := s.ExploreFacets(ctx, userID)
	if err != nil {
		return nil, err
	}
	return BuildExploreKinds(facets), nil
}

// BuildExploreKinds constructs standard Legado 5-type ExploreKind items from live library facets.
func BuildExploreKinds(facets ExploreFacets) []model.ExploreKind {
	headerStyle := func() *model.FlexChildStyle {
		wrap := true
		span := 6
		return &model.FlexChildStyle{
			LayoutFlexGrow:         0,
			LayoutFlexShrink:       1,
			LayoutFlexBasisPercent: 1,
			LayoutWrapBefore:       &wrap,
			Span:                   &span,
		}
	}
	chipStyle := func() *model.FlexChildStyle {
		span := 2
		return &model.FlexChildStyle{
			LayoutFlexGrow:         1,
			LayoutFlexShrink:       1,
			LayoutFlexBasisPercent: -1,
			Span:                   &span,
		}
	}
	mkChip := func(id, title, fk, fv string) model.ExploreKind {
		k := model.ExploreKind{Id: id, Title: title, Type: model.ExploreKindTypeURL, Style: chipStyle()}
		if fk != "" {
			k.FilterKey = new(fk)
			k.FilterValue = new(fv)
		}
		return k
	}

	out := []model.ExploreKind{
		{Id: "section:browse", Title: "Browse", Type: model.ExploreKindTypeText, Style: headerStyle()},
		mkChip("all", "All Books", "", ""),
		mkChip("sort:added", "Recently Added", "sort", "added"),
		mkChip("sort:updated", "Recently Updated", "sort", "updated"),
		mkChip("status:reading", "Reading", "status", "reading"),
		mkChip("status:unread", "Unread", "status", "unread"),
		mkChip("status:finished", "Finished", "status", "finished"),
	}

	visibleShelves := make([]model.ShelfNode, 0, len(facets.Shelves))
	for _, sh := range facets.Shelves {
		if !sh.Hidden {
			visibleShelves = append(visibleShelves, sh)
		}
	}
	if len(visibleShelves) > 0 {
		out = append(out, model.ExploreKind{
			Id: "section:shelves", Title: "Shelves", Type: model.ExploreKindTypeText, Style: headerStyle(),
		})
		slices.SortFunc(visibleShelves, func(a, b model.ShelfNode) int {
			if c := cmp.Compare(b.TotalCount, a.TotalCount); c != 0 {
				return c
			}
			return cmp.Compare(a.Path, b.Path)
		})
		for _, sh := range visibleShelves[:min(maxExploreKindItems, len(visibleShelves))] {
			out = append(out, mkChip("shelf:"+sh.Path, sh.Path, "shelf", sh.Path))
		}
	}

	if len(facets.Tags) > 0 {
		out = append(out, model.ExploreKind{
			Id: "section:tags", Title: "Tags", Type: model.ExploreKindTypeText, Style: headerStyle(),
		})
		tags := slices.Clone(facets.Tags)
		slices.SortFunc(tags, func(a, b model.TagCount) int {
			if c := cmp.Compare(b.Count, a.Count); c != 0 {
				return c
			}
			return cmp.Compare(a.Name, b.Name)
		})
		for _, tg := range tags[:min(maxExploreKindItems, len(tags))] {
			out = append(out, mkChip("tag:"+tg.Name, tg.Name, "tag", tg.Name))
		}
	}
	return out
}

// BuildExploreFilters creates structured facet filter groups populated from live library counts.
func BuildExploreFilters(facets ExploreFacets) []model.ExploreFilterGroup {
	optCount := func(n int) *int {
		if n <= 0 {
			return nil
		}
		return new(n)
	}

	shelfOpts := make([]model.ExploreFilterOption, 0, len(facets.Shelves))
	for _, sh := range facets.Shelves {
		if sh.Hidden {
			continue
		}
		shelfOpts = append(shelfOpts, model.ExploreFilterOption{
			Value: sh.Path,
			Label: sh.Path,
			Count: optCount(sh.TotalCount),
		})
	}

	tags := slices.Clone(facets.Tags)
	slices.SortFunc(tags, func(a, b model.TagCount) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	tagOpts := make([]model.ExploreFilterOption, 0, len(tags))
	for _, tg := range tags {
		tagOpts = append(tagOpts, model.ExploreFilterOption{
			Value: tg.Name,
			Label: tg.Name,
			Count: optCount(tg.Count),
		})
	}

	formatOpts := make([]model.ExploreFilterOption, 0, len(supportedFormats))
	for _, f := range supportedFormats {
		if cnt := facets.Formats[string(f)]; cnt > 0 {
			formatOpts = append(formatOpts, model.ExploreFilterOption{
				Value: string(f),
				Label: string(f),
				Count: optCount(cnt),
			})
		}
	}

	statusOpts := []model.ExploreFilterOption{
		{Value: string(model.ReadingStatusUnread), Label: "Unread", Count: optCount(facets.Statuses[string(model.ReadingStatusUnread)])},
		{Value: string(model.ReadingStatusReading), Label: "Reading", Count: optCount(facets.Statuses[string(model.ReadingStatusReading)])},
		{Value: string(model.ReadingStatusFinished), Label: "Finished", Count: optCount(facets.Statuses[string(model.ReadingStatusFinished)])},
		{Value: string(model.ReadingStatusAbandoned), Label: "Abandoned", Count: optCount(facets.Statuses[string(model.ReadingStatusAbandoned)])},
	}

	workTypeOpts := []model.ExploreFilterOption{
		{Value: string(model.WorkTypePublished), Label: "Published", Count: optCount(facets.WorkTypes[string(model.WorkTypePublished)])},
		{Value: string(model.WorkTypeWebnovel), Label: "Webnovel", Count: optCount(facets.WorkTypes[string(model.WorkTypeWebnovel)])},
		{Value: string(model.WorkTypeComic), Label: "Comic", Count: optCount(facets.WorkTypes[string(model.WorkTypeComic)])},
		{Value: string(model.WorkTypeDocument), Label: "Document", Count: optCount(facets.WorkTypes[string(model.WorkTypeDocument)])},
		{Value: string(model.WorkTypeAudiobook), Label: "Audiobook", Count: optCount(facets.WorkTypes[string(model.WorkTypeAudiobook)])},
		{Value: string(model.WorkTypeUnknown), Label: "Unknown", Count: optCount(facets.WorkTypes[string(model.WorkTypeUnknown)])},
	}

	sortOpts := []model.ExploreFilterOption{
		{Value: "added", Label: "Recently Added"},
		{Value: "updated", Label: "Recently Updated"},
		{Value: "title", Label: "Title"},
		{Value: "author", Label: "Author"},
		{Value: "lastRead", Label: "Last Read"},
		{Value: "relevance", Label: "Relevance"},
	}

	selectType := "select"
	sortType := "sort"
	return []model.ExploreFilterGroup{
		{Key: "shelf", Label: "Shelf", Type: &selectType, Options: shelfOpts},
		{Key: "tag", Label: "Tag", Type: &selectType, Options: tagOpts},
		{Key: "format", Label: "Format", Type: &selectType, Options: formatOpts},
		{Key: "status", Label: "Reading Status", Type: &selectType, Options: statusOpts},
		{Key: "workType", Label: "Work Type", Type: &selectType, Options: workTypeOpts},
		{Key: "sort", Label: "Sort", Type: &sortType, Options: sortOpts},
	}
}

// DecodeExploreKindID applies an explore kindId preset onto lq.
// When recursiveSet is false and kindId selects a non-empty shelf, Recursive defaults to true so
// clicking a parent shelf node in explore surfaces books from its sub-shelves too.
func DecodeExploreKindID(kindID string, lq *ListQuery, _ bool) error {
	if len(kindID) > maxKindIDLen {
		return apperr.BadRequest("kindId too long")
	}
	if kindID == "" || kindID == "all" || strings.HasPrefix(kindID, "section:") {
		return nil
	}
	kind, val, ok := strings.Cut(kindID, ":")
	if !ok {
		return apperr.BadRequest("unknown explore kindId")
	}
	switch kind {
	case "sort":
		if val != "relevance" {
			if _, exists := sortKeys[val]; !exists {
				return apperr.BadRequest("unknown sort kindId")
			}
		}
		lq.Sort = val
	case "status":
		if !model.IsValidReadingStatus(val) {
			return apperr.BadRequest("unknown status kindId")
		}
		lq.Status = val
	case "shelf":
		s := NormalizeShelf(val)
		lq.Shelf = &s
		if s != "" {
			lq.Recursive = true
		}
	case "tag":
		val = strings.TrimSpace(val)
		if val == "" {
			return apperr.BadRequest("empty tag kindId")
		}
		if lq.Tag == "" {
			lq.Tag = val
		}
		lq.Tags = append(lq.Tags, val)
	case "format":
		f := Format(strings.ToUpper(val))
		if _, ok := formatByExt[f.Ext()]; !ok {
			return apperr.BadRequest("unknown format kindId")
		}
		lq.Format = string(f)
	case "workType":
		if !model.IsValidWorkType(val) {
			return apperr.BadRequest("unknown workType kindId")
		}
		lq.WorkType = val
	default:
		return apperr.BadRequest("unknown explore kindId")
	}
	return nil
}
