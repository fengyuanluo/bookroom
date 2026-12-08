package library

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/fengyuanluo/bookroom-sdk/explore"
	"github.com/fengyuanluo/bookroom-sdk/protocol"
	"github.com/fengyuanluo/bookroom-sdk/relevance"

	"bookroom/internal/apperr"
	"bookroom/internal/model"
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
	if relevance.NormalizeTitleForMatch(rawQuery) != "" {
		return true
	}
	_, ok := protocol.NormalizeISBN(rawQuery)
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
	if isbn13, ok := protocol.NormalizeISBN(tok); ok {
		parts = append(parts, `w.isbn = ?`)
		args = append(args, isbn13)
	}
	if folded := relevance.NormalizeTitleForMatch(tok); folded != "" && folded != strings.ToLower(tok) {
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
		tokens := strings.Fields(q)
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
		addTag(t)
	}
	for _, t := range tags {
		// instr on the JSON text is a cheap prefilter; json_each makes the match exact.
		tagJSON, _ := json.Marshal(t)
		lib.add("instr(w.tags, ?) > 0 AND EXISTS (SELECT 1 FROM json_each(w.tags) WHERE value = ?)", string(tagJSON), t)
	}
	if lq.Format != "" {
		lib.add("w.id IN (SELECT lb.work_id FROM library_books lb WHERE lb.format = ?)", lq.Format)
	}
	if lq.WorkType != "" {
		lib.add("w.work_type = ?", lq.WorkType)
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

func buildRelevanceExactFilter(rawQuery string) filter {
	var pf filter
	q := strings.TrimSpace(rawQuery)
	if q == "" {
		return pf
	}
	var parts []string
	var args []any

	if isbn13, ok := protocol.NormalizeISBN(q); ok {
		parts = append(parts, `(w.isbn != '' AND w.isbn = ?)`)
		args = append(args, isbn13)
	}
	if nt := store.NormWorkTitle(q); nt != "" {
		parts = append(parts, `(w.norm_title != '' AND w.norm_title = ?)`)
		args = append(args, nt)
	}
	na := store.NormWorkAuthor(q)
	if na != "" {
		parts = append(parts, `(w.norm_author != '' AND w.norm_author = ?)`)
		args = append(args, na)
	}
	parts = append(parts, `w.title = ? COLLATE NOCASE`)
	args = append(args, q)

	if ft := relevance.NormalizeTitleForMatch(q); ft != "" && ft != strings.ToLower(q) {
		parts = append(parts, `(w.norm_title != '' AND w.norm_title = ?)`, `w.title = ? COLLATE NOCASE`)
		args = append(args, ft, ft)
	}
	if fa := relevance.NormalizeAuthorForMatch([]string{q}); fa != "" && fa != na && fa != strings.ToLower(q) {
		parts = append(parts, `(w.norm_author != '' AND w.norm_author = ?)`)
		args = append(args, fa)
	}

	if len(parts) > 0 {
		pf.add("("+strings.Join(parts, " OR ")+")", args...)
	}
	return pf
}

func buildRelevancePrefixFilter(rawQuery string) filter {
	var pf filter
	q := strings.TrimSpace(rawQuery)
	if q == "" {
		return pf
	}
	parts := []string{`(w.title COLLATE NOCASE >= ? AND w.title COLLATE NOCASE < ?)`}
	args := []any{q, q + "\U0010ffff"}

	if ft := relevance.NormalizeTitleForMatch(q); ft != "" && ft != strings.ToLower(q) {
		parts = append(parts, `(w.title COLLATE NOCASE >= ? AND w.title COLLATE NOCASE < ?)`)
		args = append(args, ft, ft+"\U0010ffff")
	}

	pf.add("("+strings.Join(parts, " OR ")+")", args...)
	return pf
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
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, 1+len(chunk))
		args = append(args, userID)
		for _, id := range chunk {
			args = append(args, id)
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

	// Single unordered probe scan up to maxRelevanceCandidate+1 avoids 20k random index lookups
	// on rare/zero-hit searches while resolving <= 2000 matches in 1 sequential SQL pass.
	probeQuery := `SELECT ` + relevanceCandSelectCols + fromJoin + baseWhereSQL + ` LIMIT ?`
	candRows, err := s.scanRelevanceCandRows(ctx, probeQuery, append(slices.Clone(baseArgs), maxRelevanceCandidate+1), 64)
	if err != nil {
		return model.BookPage{}, err
	}
	if len(candRows) == 0 {
		return model.BookPage{Items: []model.Book{}, Total: 0}, nil
	}

	if len(candRows) > maxRelevanceCandidate {
		// Multi-stage candidate pre-filtering (SRV-LIB-002): pull indexed exact title/author/ISBN
		// and title-prefix matches first via a single UNION ALL pass, then newest works by created_at DESC.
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
		for _, pf := range []filter{buildRelevanceExactFilter(lq.Q), buildRelevancePrefixFilter(lq.Q)} {
			if len(pf.where) == 0 {
				continue
			}
			pWhere := append(slices.Clone(baseWhere), pf.where...)
			unionParts = append(unionParts, `SELECT * FROM (SELECT `+relevanceCandSelectCols+fromJoin+
				` WHERE `+strings.Join(pWhere, " AND ")+` ORDER BY w.created_at DESC, w.id DESC LIMIT ?)`)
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
			query := `SELECT ` + relevanceCandSelectCols + fromJoin + baseWhereSQL +
				` ORDER BY w.created_at DESC, w.id DESC LIMIT ?`
			rr, err := s.scanRelevanceCandRows(ctx, query, append(slices.Clone(baseArgs), maxRelevanceCandidate), maxRelevanceCandidate)
			if err != nil {
				return model.BookPage{}, err
			}
			appendUnique(rr)
		}
	}

	scorer := s.relScorer()
	pq := scorer.PrepareQuery(lq.Q)
	listCache := make(map[string][]string, 128)
	type scoredRow struct {
		id        string
		createdAt int64
		detail    relevance.ScoreBreakdown
	}
	prec := lq.precisionEnabled()
	scored := make([]scoredRow, 0, len(candRows))
	for i := range candRows {
		r := &candRows[i]
		detail := scorer.ScorePrepared(pq, relevanceCandFromFields(
			r.title, r.authorsJSON, r.series, r.description, r.isbn, r.tagsJSON, r.hasCover, listCache,
		))
		if prec && detail.Bucket == relevance.BucketNone {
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
	detailByID := make(map[string]relevance.ScoreBreakdown, end-start)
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
	detail relevance.ScoreBreakdown
}

func attachRelevanceScore(b *model.Book, detail relevance.ScoreBreakdown) {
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

func relevanceCandFromFields(title, authorsJSON, series, description, isbn, tagsJSON string, hasCover bool, cache map[string][]string) relevance.Candidate {
	return relevance.Candidate{
		Title:       title,
		Authors:     decodeCachedList(cache, authorsJSON),
		ISBN:        isbn,
		Description: candidateDesc(series, description),
		Tags:        decodeCachedList(cache, tagsJSON),
		HasCover:    hasCover,
	}
}

func workRelevanceCandidate(w *db.Work) relevance.Candidate {
	return relevance.Candidate{
		Title:       w.Title,
		Authors:     decodeList(w.Authors),
		ISBN:        w.Isbn,
		Description: candidateDesc(w.Series, w.Description),
		Tags:        decodeList(w.Tags),
		HasCover:    w.CoverFile != "",
	}
}

func bookRelevanceCandidate(b model.Book) relevance.Candidate {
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
	return relevance.Candidate{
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
	pq := relevance.PrepareQuery(rawQuery)
	scored := make([]scoredBook, 0, len(books))
	for _, b := range books {
		detail := relevance.ScorePrepared(pq, bookRelevanceCandidate(b))
		if precision && detail.Bucket == relevance.BucketNone {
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
func (s *Service) ExploreFacets(ctx context.Context, userID string) (ExploreFacets, error) {
	shelves, err := s.Shelves(ctx, userID)
	if err != nil {
		return ExploreFacets{}, err
	}
	tags, err := s.Tags(ctx)
	if err != nil {
		return ExploreFacets{}, err
	}
	facets := ExploreFacets{
		Shelves:   shelves,
		Tags:      tags,
		Formats:   map[string]int{},
		WorkTypes: map[string]int{},
		Statuses:  map[string]int{},
	}

	wtRows, err := s.st.R.QueryContext(ctx, `SELECT work_type, COUNT(*) FROM works GROUP BY work_type`)
	if err != nil {
		return ExploreFacets{}, err
	}
	defer wtRows.Close()
	for wtRows.Next() {
		var wt string
		var cnt int
		if err := wtRows.Scan(&wt, &cnt); err != nil {
			return ExploreFacets{}, err
		}
		facets.WorkTypes[wt] += cnt
	}
	if err := wtRows.Err(); err != nil {
		return ExploreFacets{}, err
	}

	fmtRows, err := s.st.R.QueryContext(ctx, `SELECT format, COUNT(DISTINCT work_id) FROM library_books GROUP BY format`)
	if err != nil {
		return ExploreFacets{}, err
	}
	defer fmtRows.Close()
	for fmtRows.Next() {
		var f string
		var cnt int
		if err := fmtRows.Scan(&f, &cnt); err != nil {
			return ExploreFacets{}, err
		}
		facets.Formats[f] += cnt
	}
	if err := fmtRows.Err(); err != nil {
		return ExploreFacets{}, err
	}

	if userID != "" {
		statusRows, err := s.st.R.QueryContext(ctx, `SELECT reading_status, COUNT(*) FROM user_work_states
			WHERE user_id = ? AND reading_status != ''
			GROUP BY reading_status`, userID)
		if err != nil {
			return ExploreFacets{}, err
		}
		defer statusRows.Close()
		for statusRows.Next() {
			var st string
			var cnt int
			if err := statusRows.Scan(&st, &cnt); err != nil {
				return ExploreFacets{}, err
			}
			facets.Statuses[st] += cnt
		}
		if err := statusRows.Err(); err != nil {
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
		ProtocolVersion: protocol.ProtocolVersion,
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

// BuildExploreKinds constructs 6-column flex-laid-out ExploreKind items from live library facets.
func BuildExploreKinds(facets ExploreFacets) []model.ExploreKind {
	sectionStyle := func() *protocol.FlexChildStyle {
		st := explore.DefaultFlexChildStyle()
		st.LayoutFlexBasisPercent = 1
		st.LayoutWrapBefore = true
		return &st
	}
	chipStyle := func() *protocol.FlexChildStyle {
		st := explore.DefaultFlexChildStyle()
		return &st
	}

	protoKinds := []protocol.ExploreKind{
		{ID: "section:browse", Title: "Browse", Type: protocol.ExploreKindSection, Style: sectionStyle()},
		{ID: "all", Title: "All Books", Type: protocol.ExploreKindURL, Style: chipStyle()},
		{ID: "sort:added", Title: "Recently Added", Type: protocol.ExploreKindURL, FilterKey: "sort", FilterValue: "added", Style: chipStyle()},
		{ID: "sort:updated", Title: "Recently Updated", Type: protocol.ExploreKindURL, FilterKey: "sort", FilterValue: "updated", Style: chipStyle()},
		{ID: "status:reading", Title: "Reading", Type: protocol.ExploreKindURL, FilterKey: "status", FilterValue: "reading", Style: chipStyle()},
		{ID: "status:unread", Title: "Unread", Type: protocol.ExploreKindURL, FilterKey: "status", FilterValue: "unread", Style: chipStyle()},
		{ID: "status:finished", Title: "Finished", Type: protocol.ExploreKindURL, FilterKey: "status", FilterValue: "finished", Style: chipStyle()},
	}

	if len(facets.Shelves) > 0 {
		protoKinds = append(protoKinds, protocol.ExploreKind{
			ID: "section:shelves", Title: "Shelves", Type: protocol.ExploreKindSection, Style: sectionStyle(),
		})
		shelves := slices.Clone(facets.Shelves)
		slices.SortFunc(shelves, func(a, b model.ShelfNode) int {
			if c := cmp.Compare(b.TotalCount, a.TotalCount); c != 0 {
				return c
			}
			return cmp.Compare(a.Path, b.Path)
		})
		for _, sh := range shelves[:min(maxExploreKindItems, len(shelves))] {
			protoKinds = append(protoKinds, protocol.ExploreKind{
				ID:          "shelf:" + sh.Path,
				Title:       sh.Path,
				Type:        protocol.ExploreKindURL,
				FilterKey:   "shelf",
				FilterValue: sh.Path,
				Style:       chipStyle(),
			})
		}
	}

	if len(facets.Tags) > 0 {
		protoKinds = append(protoKinds, protocol.ExploreKind{
			ID: "section:tags", Title: "Tags", Type: protocol.ExploreKindSection, Style: sectionStyle(),
		})
		tags := slices.Clone(facets.Tags)
		slices.SortFunc(tags, func(a, b model.TagCount) int {
			if c := cmp.Compare(b.Count, a.Count); c != 0 {
				return c
			}
			return cmp.Compare(a.Name, b.Name)
		})
		for _, tg := range tags[:min(maxExploreKindItems, len(tags))] {
			protoKinds = append(protoKinds, protocol.ExploreKind{
				ID:          "tag:" + tg.Name,
				Title:       tg.Name,
				Type:        protocol.ExploreKindURL,
				FilterKey:   "tag",
				FilterValue: tg.Name,
				Style:       chipStyle(),
			})
		}
	}

	rows := explore.CalculateFlexRows(protoKinds, 6)
	idx := 0
	for _, row := range rows {
		for _, item := range row {
			if idx < len(protoKinds) && protoKinds[idx].Style != nil {
				protoKinds[idx].Style.Span = item.Span
			}
			idx++
		}
	}

	out := make([]model.ExploreKind, len(protoKinds))
	for i, k := range protoKinds {
		out[i] = toAPIExploreKind(k)
	}
	return out
}

func toAPIExploreKind(k protocol.ExploreKind) model.ExploreKind {
	out := model.ExploreKind{
		Id:    k.ID,
		Title: k.Title,
		Type:  model.ExploreKindType(k.Type),
	}
	if k.DisplayName != "" {
		out.DisplayName = new(k.DisplayName)
	}
	if k.Interactive {
		out.Interactive = new(true)
	}
	if k.HasAction {
		out.HasAction = new(true)
	}
	if len(k.Chars) > 0 {
		out.Chars = new(slices.Clone(k.Chars))
	}
	if k.Default != "" {
		out.Default = new(k.Default)
	}
	if k.Value != "" {
		out.Value = new(k.Value)
	}
	if k.Error != "" {
		out.Error = new(k.Error)
	}
	if k.FilterKey != "" {
		out.FilterKey = new(k.FilterKey)
	}
	if k.FilterValue != "" {
		out.FilterValue = new(k.FilterValue)
	}
	if k.Style != nil {
		st := model.FlexChildStyle{
			LayoutFlexGrow:         k.Style.LayoutFlexGrow,
			LayoutFlexShrink:       k.Style.LayoutFlexShrink,
			LayoutFlexBasisPercent: k.Style.LayoutFlexBasisPercent,
		}
		if k.Style.LayoutAlignSelf != "" {
			st.LayoutAlignSelf = new(k.Style.LayoutAlignSelf)
		}
		if k.Style.LayoutJustifySelf != "" {
			st.LayoutJustifySelf = new(k.Style.LayoutJustifySelf)
		}
		if k.Style.LayoutWrapBefore {
			st.LayoutWrapBefore = new(true)
		}
		if k.Style.Span > 0 {
			st.Span = new(k.Style.Span)
		}
		out.Style = &st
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
