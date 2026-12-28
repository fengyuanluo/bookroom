package readest

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"bookroom/internal/apperr"
	"bookroom/internal/auth"
	"bookroom/internal/library"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// batch bounds the IN (...) lists of one query.
const batch = 500

// F-17 pull bounds: every collection is server-capped (default == max page), and
// trailing-timestamp tie completion is itself capped, so one pull materializes at
// most maxPullLimit+maxPullTieExtra rows per collection regardless of client input
// (negative/huge limits clamp instead of meaning "full table").
const (
	defaultPullLimit  = 1000
	maxPullLimit      = 5000
	maxPullTieExtra   = 5000
	maxPullTieHardCap = 100000
)

func clampPullLimit(limit int) int {
	if limit <= 0 {
		return defaultPullLimit
	}
	return min(limit, maxPullLimit)
}

// Push array caps keep a single sync transaction bounded so one client cannot stall the write pool.
const (
	maxSyncPushBooks     = 2000
	maxSyncPushConfigs   = 2000
	maxSyncPushNotes     = 2000
	maxSyncPushStatBooks = 2000
	maxSyncPushStatPages = 5000
)

// Sync implements GET/POST /api/sync.
type Sync struct {
	st *store.Store
}

// NewSync builds the sync service.
func NewSync(st *store.Store) *Sync { return &Sync{st: st} }

// Fail builds a Readest-style error.
func Fail(status int, msg string) *apperr.Error {
	return apperr.WithBody(status, model.ReadestError{Error: msg})
}

// PullParams are the query parameters of GET /api/sync.
type PullParams struct {
	Since    string
	Type     string
	Book     string
	MetaHash string
	// Limit bounds the page size of every returned collection; <=0 uses the server
	// default and values above the server maximum clamp (F-17).
	Limit int
}

// completePullTie merges trailing-timestamp tie rows into a pull page without
// ever letting the client's strict >cursor skip rows (audit2 B2-07): if the
// tie group exceeds the cap, the whole trailing group is withheld (cursor
// stays before it) unless the page consists solely of that group, in which
// case the full group is fetched — correctness over the materialization cap
// for that pathological page.
func completePullTie[T any](rows, extra []T, limit int, tsOf func(T) int64, keyOf func(T) string, fetchAll func() ([]T, error)) ([]T, error) {
	seen := make(map[string]bool, len(rows))
	for _, r := range rows {
		seen[keyOf(r)] = true
	}
	capHit := false
	for _, r := range extra {
		k := keyOf(r)
		if seen[k] {
			continue
		}
		if len(rows) >= limit+maxPullTieExtra {
			// An unseen tie row could not be merged: the trailing tie group
			// exceeds the completion cap (audit2 B2-07).
			capHit = true
			continue
		}
		rows = append(rows, r)
		seen[k] = true
	}
	if !capHit {
		return rows, nil // every fetched tie row was merged
	}
	if len(rows) == 0 {
		return fetchAll()
	}
	trailing := tsOf(rows[len(rows)-1])
	cut := len(rows)
	for cut > 0 && tsOf(rows[cut-1]) == trailing {
		cut--
	}
	// Withholding the over-cap trailing group is only safe when the returned
	// page still has >= limit rows: clients treat len < limit as the last
	// page and would otherwise stop before ever fetching the withheld group.
	// If the withhold would leave a short page, fetch the whole tie group and
	// preserve the earlier prefix rows[:cut] (real SQL fetchAll closures return
	// only trailing-timestamp rows, so returning fetchAll() alone would drop rows[:cut]).
	if cut >= limit {
		return rows[:cut], nil
	}
	all, err := fetchAll()
	if err != nil {
		return nil, err
	}
	if len(all) > maxPullTieHardCap {
		return nil, Fail(http.StatusInternalServerError, "sync tie group exceeded maximum materialization cap")
	}
	if cut == 0 {
		return all, nil
	}
	merged := make([]T, 0, cut+len(all))
	prefixSeen := make(map[string]bool, cut)
	for _, r := range rows[:cut] {
		merged = append(merged, r)
		prefixSeen[keyOf(r)] = true
	}
	for _, r := range all {
		if !prefixSeen[keyOf(r)] {
			merged = append(merged, r)
		}
	}
	return merged, nil
}

// Pull returns rows changed since the cursor. Collections are fetched concurrently
// on the read pool and each is bounded by clampPullLimit plus capped tie completion.
func (s *Sync) Pull(ctx context.Context, userID string, p PullParams) (model.ReadestPullResponse, error) {
	res := model.ReadestPullResponse{
		Books: []model.ReadestBookRow{}, Configs: []model.ReadestConfigRow{}, Notes: []model.ReadestNoteRow{},
		StatBooks: []model.ReadestStatBook{}, StatPages: []model.ReadestStatPage{},
	}
	cur, err := parseSinceCursor(p.Since, p.Type)
	if err != nil {
		return res, err
	}
	since := cur.since
	afterHash := cur.afterHash
	var book, meta any
	if p.Book != "" {
		book = p.Book
	}
	if p.MetaHash != "" {
		meta = p.MetaHash
	}
	limit := clampPullLimit(p.Limit)
	q := s.st.Q

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	run := func(i int, fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(); err != nil {
				errs[i] = err
				cancel()
			}
		}()
	}

	if p.Type == "" || p.Type == "books" {
		run(0, func() error {
			var rows []db.Book
			var err error
			if afterHash != "" {
				rows, err = q.PullBooksPageAfter(ctx, db.PullBooksPageAfterParams{
					UserID: userID, Since: since, AfterHash: afterHash, Book: book, Meta: meta, Lim: int64(limit),
				})
			} else {
				rows, err = q.PullBooksPage(ctx, db.PullBooksPageParams{UserID: userID, Since: since, Book: book, Meta: meta, Lim: int64(limit)})
			}
			if err != nil {
				return err
			}
			if len(rows) == limit && afterHash == "" {
				// Complete the page to its trailing synced_at (capped) so a strict
				// `> cursor` skips nothing within the tie bound.
				trailingAt := rows[len(rows)-1].SyncedAt
				extra, err := q.BooksAtSyncedAt(ctx, db.BooksAtSyncedAtParams{
					UserID: userID, SyncedAt: trailingAt, Book: book, Meta: meta,
					Lim: int64(limit + maxPullTieExtra + 1),
				})
				if err != nil {
					return err
				}
				rows, err = completePullTie(rows, extra, limit,
					func(r db.Book) int64 { return r.SyncedAt },
					func(r db.Book) string { return r.BookHash },
					func() ([]db.Book, error) {
						all, err := q.BooksAtSyncedAt(ctx, db.BooksAtSyncedAtParams{
							UserID: userID, SyncedAt: trailingAt, Book: book, Meta: meta, Lim: maxPullTieHardCap + 1})
						if err != nil {
							return nil, err
						}
						if len(all) > maxPullTieHardCap {
							return nil, Fail(http.StatusInternalServerError, "books tie group exceeds server limit")
						}
						return all, nil
					})
				if err != nil {
					return err
				}
			}
			if afterHash == "" {
				if len(rows) < limit {
					res.BooksTotal = new(len(rows))
				} else {
					var cnt int64
					var cerr error
					if book == nil && meta == nil {
						cnt, cerr = q.CountBooksSinceAll(ctx, db.CountBooksSinceAllParams{
							UserID: userID, Since: since,
						})
					} else {
						var bookPtr, metaPtr *string
						if p.Book != "" {
							bookPtr = &p.Book
						}
						if p.MetaHash != "" {
							metaPtr = &p.MetaHash
						}
						cnt, cerr = q.CountBooksSinceFiltered(ctx, db.CountBooksSinceFilteredParams{
							UserID: userID, Since: since, Book: bookPtr, Meta: metaPtr,
						})
					}
					if cerr != nil {
						return cerr
					}
					total := max(int(cnt), len(rows))
					res.BooksTotal = &total
				}
			}
			res.Books = make([]model.ReadestBookRow, 0, len(rows))
			for i := range rows {
				res.Books = append(res.Books, bookRow(&rows[i]))
			}
			// Readest's hotfix for its initial-sync race: an empty first pull carries one deleted dummy book.
			if len(res.Books) == 0 && since < 1000 && afterHash == "" {
				now := time.Now().UnixMilli()
				dummy := db.Book{UserID: userID, BookHash: "00000000000000000000000000000000", Format: "EPUB", Title: "Dummy Book",
					CreatedAt: &now, UpdatedAt: &now, DeletedAt: &now, SyncedAt: now}
				res.Books = append(res.Books, bookRow(&dummy))
			}
			return nil
		})
	}
	if p.Type == "" || p.Type == "configs" {
		run(1, func() error {
			var rows []db.BookConfig
			var err error
			if afterHash != "" {
				rows, err = q.PullConfigsPageAfter(ctx, db.PullConfigsPageAfterParams{
					UserID: userID, Since: since, AfterHash: afterHash, Book: book, Meta: meta, Lim: int64(limit),
				})
			} else {
				rows, err = q.PullConfigsPage(ctx, db.PullConfigsPageParams{
					UserID: userID, Since: since, Book: book, Meta: meta, Lim: int64(limit),
				})
			}
			if err != nil {
				return err
			}
			if len(rows) == limit && afterHash == "" {
				eff := effectiveAt(rows[len(rows)-1].UpdatedAt, rows[len(rows)-1].DeletedAt)
				extra, err := q.ConfigsAtEffective(ctx, db.ConfigsAtEffectiveParams{
					UserID: userID, EffectiveAt: eff, Book: book, Meta: meta, Lim: int64(limit + maxPullTieExtra + 1),
				})
				if err != nil {
					return err
				}
				rows, err = completePullTie(rows, extra, limit,
					func(r db.BookConfig) int64 { return effectiveAt(r.UpdatedAt, r.DeletedAt) },
					func(r db.BookConfig) string { return r.BookHash },
					func() ([]db.BookConfig, error) {
						all, err := q.ConfigsAtEffective(ctx, db.ConfigsAtEffectiveParams{
							UserID: userID, EffectiveAt: eff, Book: book, Meta: meta, Lim: maxPullTieHardCap + 1})
						if err != nil {
							return nil, err
						}
						if len(all) > maxPullTieHardCap {
							return nil, Fail(http.StatusInternalServerError, "configs tie group exceeds server limit")
						}
						return all, nil
					})
				if err != nil {
					return err
				}
			}
			res.Configs = make([]model.ReadestConfigRow, 0, len(rows))
			for i := range rows {
				res.Configs = append(res.Configs, configRow(&rows[i]))
			}
			return nil
		})
	}
	if p.Type == "" || p.Type == "notes" {
		run(2, func() error {
			var rows []db.BookNote
			var err error
			if afterHash != "" {
				rows, err = q.PullNotesPageAfter(ctx, db.PullNotesPageAfterParams{
					UserID: userID, Since: since, AfterHash: afterHash, AfterID: cur.afterID, Book: book, Meta: meta, Lim: int64(limit),
				})
			} else {
				rows, err = q.PullNotesPage(ctx, db.PullNotesPageParams{
					UserID: userID, Since: since, Book: book, Meta: meta, Lim: int64(limit),
				})
			}
			if err != nil {
				return err
			}
			if len(rows) == limit && afterHash == "" {
				eff := effectiveAt(rows[len(rows)-1].UpdatedAt, rows[len(rows)-1].DeletedAt)
				extra, err := q.NotesAtEffective(ctx, db.NotesAtEffectiveParams{
					UserID: userID, EffectiveAt: eff, Book: book, Meta: meta, Lim: int64(limit + maxPullTieExtra + 1),
				})
				if err != nil {
					return err
				}
				rows, err = completePullTie(rows, extra, limit,
					func(r db.BookNote) int64 { return effectiveAt(r.UpdatedAt, r.DeletedAt) },
					func(r db.BookNote) string { return r.BookHash + "|" + r.ID },
					func() ([]db.BookNote, error) {
						all, err := q.NotesAtEffective(ctx, db.NotesAtEffectiveParams{
							UserID: userID, EffectiveAt: eff, Book: book, Meta: meta, Lim: maxPullTieHardCap + 1})
						if err != nil {
							return nil, err
						}
						if len(all) > maxPullTieHardCap {
							return nil, Fail(http.StatusInternalServerError, "notes tie group exceeds server limit")
						}
						return all, nil
					})
				if err != nil {
					return err
				}
			}
			rows = dedupeNotes(rows, func(n *db.BookNote) string { return n.ID })
			res.Notes = make([]model.ReadestNoteRow, 0, len(rows))
			for i := range rows {
				res.Notes = append(res.Notes, noteRow(&rows[i]))
			}
			return nil
		})
	}
	if p.Type == "" || p.Type == "stats" {
		run(3, func() error {
			return s.pullStats(ctx, userID, cur, book, limit, &res)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

func effectiveAt(updated, deleted *int64) int64 {
	return max(ms(updated), ms(deleted))
}

func (s *Sync) pullStats(ctx context.Context, userID string, cur sinceCursor, book any, limit int, res *model.ReadestPullResponse) error {
	since := cur.since
	afterHash := cur.afterHash
	q := s.st.Q
	var statBooks []db.StatBook
	var err error
	if afterHash != "" {
		statBooks, err = q.PullStatBooksPageAfter(ctx, db.PullStatBooksPageAfterParams{UserID: userID, Since: since, AfterHash: afterHash, Lim: int64(limit)})
	} else {
		statBooks, err = q.PullStatBooksPage(ctx, db.PullStatBooksPageParams{UserID: userID, Since: since, Lim: int64(limit)})
	}
	if err != nil {
		return err
	}
	if len(statBooks) == limit && afterHash == "" {
		trailingAt := statBooks[len(statBooks)-1].UpdatedAt
		extra, err := q.StatBooksAtUpdatedAt(ctx, db.StatBooksAtUpdatedAtParams{
			UserID: userID, UpdatedAt: trailingAt, Lim: int64(limit + maxPullTieExtra + 1),
		})
		if err != nil {
			return err
		}
		statBooks, err = completePullTie(statBooks, extra, limit,
			func(b db.StatBook) int64 { return b.UpdatedAt },
			func(b db.StatBook) string { return b.BookHash },
			func() ([]db.StatBook, error) {
				all, err := q.StatBooksAtUpdatedAt(ctx, db.StatBooksAtUpdatedAtParams{
					UserID: userID, UpdatedAt: trailingAt, Lim: maxPullTieHardCap + 1})
				if err != nil {
					return nil, err
				}
				if len(all) > maxPullTieHardCap {
					return nil, Fail(http.StatusInternalServerError, "stat_books tie group exceeds server limit")
				}
				return all, nil
			})
		if err != nil {
			return err
		}
	}
	var pages []db.StatPage
	if afterHash != "" {
		pages, err = q.PullStatPagesPageAfter(ctx, db.PullStatPagesPageAfterParams{
			UserID: userID, Since: since, AfterHash: afterHash,
			AfterPage: cur.afterPage, AfterStartTime: cur.afterStartTime,
			Book: book, Lim: int64(limit),
		})
	} else {
		pages, err = q.PullStatPagesPage(ctx, db.PullStatPagesPageParams{UserID: userID, Since: since, Book: book, Lim: int64(limit)})
	}
	if err != nil {
		return err
	}
	if len(pages) == limit && afterHash == "" {
		trailingAt := pages[len(pages)-1].UpdatedAt
		extra, err := q.StatPagesAt(ctx, db.StatPagesAtParams{
			UserID: userID, UpdatedAt: trailingAt, Book: book, Lim: int64(limit + maxPullTieExtra + 1),
		})
		if err != nil {
			return err
		}
		pages, err = completePullTie(pages, extra, limit,
			func(r db.StatPage) int64 { return r.UpdatedAt },
			func(r db.StatPage) string { return fmt.Sprintf("%s|%d|%d", r.BookHash, r.Page, r.StartTime) },
			func() ([]db.StatPage, error) {
				all, err := q.StatPagesAt(ctx, db.StatPagesAtParams{
					UserID: userID, UpdatedAt: trailingAt, Book: book, Lim: maxPullTieHardCap + 1})
				if err != nil {
					return nil, err
				}
				if len(all) > maxPullTieHardCap {
					return nil, Fail(http.StatusInternalServerError, "stat_pages tie group exceeds server limit")
				}
				return all, nil
			})
		if err != nil {
			return err
		}
	}
	byHash := map[string]db.StatBook{}
	order := []string{}
	maxLiveUpdated := since
	for _, b := range statBooks {
		byHash[b.BookHash] = b
		order = append(order, b.BookHash)
		if b.UpdatedAt > maxLiveUpdated {
			maxLiveUpdated = b.UpdatedAt
		}
	}
	// Cross-device reading stats deletion (Readest v0.12.26, #7494/#7664): flag every page event of a deleted
	// book whose start_time*1000 < deleted_at. F-17: deletions are fetched bounded —
	// those since the cursor (capped) plus those for hashes on this page — instead of
	// materializing every deleted stat_book on every pull.
	deletedAt := map[string]int64{}
	deletions, err := q.DeletedStatBooksSince(ctx, db.DeletedStatBooksSinceParams{
		UserID: userID, Since: since, Lim: int64(limit + maxPullTieExtra),
	})
	if err != nil {
		return err
	}
	mergeDeletion := func(d db.StatBook) {
		deletedAt[d.BookHash] = ms(d.DeletedAt)
		if d.UpdatedAt > since {
			if _, ok := byHash[d.BookHash]; !ok {
				if len(order) >= limit+maxPullTieExtra {
					return
				}
				order = append(order, d.BookHash)
			}
			// A tombstone whose updated_at is newer than any live stat_book on
			// this page must not advance the client's strict >cursor past
			// unpulled stat_books updates (audit review fix). Keep its
			// deleted_at so deletion propagates, but cap updated_at at the
			// page's live cursor.
			if d.UpdatedAt > maxLiveUpdated {
				d.UpdatedAt = maxLiveUpdated
			}
			byHash[d.BookHash] = d
		}
	}
	for _, d := range deletions {
		mergeDeletion(d)
	}
	pageHashes := make([]string, 0, len(pages))
	seenHash := map[string]bool{}
	for _, pg := range pages {
		if !seenHash[pg.BookHash] {
			seenHash[pg.BookHash] = true
			pageHashes = append(pageHashes, pg.BookHash)
		}
	}
	for start := 0; start < len(pageHashes); start += batch {
		rows, err := q.DeletedStatBooksByHashes(ctx, db.DeletedStatBooksByHashesParams{
			UserID: userID, Hashes: pageHashes[start:min(start+batch, len(pageHashes))],
		})
		if err != nil {
			return err
		}
		for _, d := range rows {
			if _, ok := deletedAt[d.BookHash]; !ok {
				deletedAt[d.BookHash] = ms(d.DeletedAt)
			}
		}
	}
	res.StatBooks = make([]model.ReadestStatBook, 0, len(order))
	for _, h := range order {
		b := byHash[h]
		res.StatBooks = append(res.StatBooks, statBookRow(&b))
	}
	res.StatPages = make([]model.ReadestStatPage, 0, len(pages))
	for i := range pages {
		pg := &pages[i]
		if at, ok := deletedAt[pg.BookHash]; ok && pg.StartTime*1000 < at {
			if pg.DeletedAt == nil || at > *pg.DeletedAt {
				pg.DeletedAt = new(at)
			}
		}
		res.StatPages = append(res.StatPages, statPageRow(pg))
	}
	return nil
}

// Push merges a client's changes and returns the authoritative rows.
func (s *Sync) Push(ctx context.Context, user auth.User, req model.ReadestPushRequest) (model.ReadestPushResponse, error) {
	res := model.ReadestPushResponse{Books: []model.ReadestBookRow{}, Configs: []model.ReadestConfigRow{}, Notes: []model.ReadestNoteRow{}}
	limits := []struct {
		name string
		n    int
		max  int
	}{
		{"books", lenDeref(req.Books), maxSyncPushBooks},
		{"configs", lenDeref(req.Configs), maxSyncPushConfigs},
		{"notes", lenDeref(req.Notes), maxSyncPushNotes},
		{"statBooks", lenDeref(req.StatBooks), maxSyncPushStatBooks},
		{"statPages", lenDeref(req.StatPages), maxSyncPushStatPages},
	}
	for _, l := range limits {
		if l.n > l.max {
			return res, Fail(http.StatusRequestEntityTooLarge, fmt.Sprintf("%s length %d exceeds max %d", l.name, l.n, l.max))
		}
	}
	// Pre-normalize incoming tts_packs payloads outside the SQLite write transaction
	// so large JSON decode/dedup work never holds the sole write lock.
	var preparedConfigs []model.ReadestConfigIn
	if req.Configs != nil {
		preparedConfigs = make([]model.ReadestConfigIn, len(*req.Configs))
		copy(preparedConfigs, *req.Configs)
		for i := range preparedConfigs {
			if raw := rawJSON(preparedConfigs[i].TtsPacks); raw != nil && *raw != "" {
				norm := encodeTTSPacks(parseTTSPacks(raw))
				preparedConfigs[i].TtsPacks = json.RawMessage(norm)
			}
		}
	}
	now := time.Now().UnixMilli()
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		// Monotonic per-user synced_at prevents cross-book same-ms pushes from being skipped
		// by a client whose cursor already advanced to that millisecond.
		syncAt := now
		if req.Books != nil || req.Configs != nil {
			maxSynced, merr := q.MaxUserBookSyncedAt(ctx, user.ID)
			if merr != nil {
				return merr
			}
			if maxSynced >= syncAt {
				syncAt = maxSynced + 1
			}
		}
		touchedWorks := map[string]bool{}
		var outBookHashes []string
		// Phase 1: Merge and persist incoming books and configs, recording touched work IDs.
		if req.Books != nil {
			var err error
			outBookHashes, err = pushBooks(ctx, q, user, *req.Books, now, syncAt, touchedWorks)
			if err != nil {
				return err
			}
		}
		if req.Configs != nil {
			if err := pushConfigs(ctx, q, user.ID, preparedConfigs, now, syncAt, touchedWorks, &res); err != nil {
				return err
			}
		}
		// Phase 2: Converge work-level shelf, reading status, and pure reading progress across touched works.
		if len(touchedWorks) > 0 {
			workIDs := make([]string, 0, len(touchedWorks))
			for wid := range touchedWorks {
				workIDs = append(workIDs, wid)
			}
			if err := library.SyncWorkStatesTx(ctx, q, user.ID, workIDs, syncAt); err != nil {
				return err
			}
		}
		// Phase 3: Re-read authoritative db.Book rows in input order so sibling state convergence and config
		// progress piggybacking are reflected in res.Books.
		if len(outBookHashes) > 0 {
			uniq := uniqueStrings(outBookHashes)
			finalByHash := make(map[string]db.Book, len(uniq))
			for start := 0; start < len(uniq); start += batch {
				rows, err := q.GetBooksByHashes(ctx, db.GetBooksByHashesParams{
					UserID: user.ID,
					Hashes: uniq[start:min(start+batch, len(uniq))],
				})
				if err != nil {
					return err
				}
				for i := range rows {
					finalByHash[rows[i].BookHash] = rows[i]
				}
			}
			for _, h := range outBookHashes {
				if b, ok := finalByHash[h]; ok {
					res.Books = append(res.Books, bookRow(&b))
				}
			}
		}
		if req.Notes != nil {
			if err := pushNotes(ctx, q, user.ID, *req.Notes, now, &res); err != nil {
				return err
			}
		}
		if req.StatBooks != nil {
			// Readest v0.12.26 (#7664, #8095/#8097): strip NUL bytes from title/authors; keep live upserts
			// from clearing deleted_at, and stamp deletions with server current time.
			// F-36: dedupe by hash (last wins, as sequential upserts did) then one
			// json_each statement per 500 instead of one statement per row.
			type statBookItem struct {
				BookHash string `json:"book_hash"`
				Title    string `json:"title"`
				Authors  string `json:"authors"`
				deleted  bool
			}
			byHash := map[string]*statBookItem{}
			var order []string
			for _, b := range *req.StatBooks {
				if b.BookHash == "" {
					continue
				}
				item := &statBookItem{
					BookHash: b.BookHash, Title: sanitizeStr(b.Title), Authors: sanitizeStr(b.Authors),
					deleted: (b.DeletedAt != nil && *b.DeletedAt != "") || (b.DeletedAtMs != nil && *b.DeletedAtMs != 0),
				}
				if _, ok := byHash[b.BookHash]; !ok {
					order = append(order, b.BookHash)
				}
				byHash[b.BookHash] = item
			}
			var live, deleted []statBookItem
			for _, h := range order {
				if byHash[h].deleted {
					deleted = append(deleted, *byHash[h])
				} else {
					live = append(live, *byHash[h])
				}
			}
			for start := 0; start < len(live); start += batch {
				payload, err := json.Marshal(live[start:min(start+batch, len(live))])
				if err != nil {
					return err
				}
				if err := q.BatchUpsertStatBooks(ctx, db.BatchUpsertStatBooksParams{UserID: user.ID, Now: now, Items: string(payload)}); err != nil {
					return err
				}
			}
			for start := 0; start < len(deleted); start += batch {
				payload, err := json.Marshal(deleted[start:min(start+batch, len(deleted))])
				if err != nil {
					return err
				}
				if err := q.BatchDeleteStatBooks(ctx, db.BatchDeleteStatBooksParams{UserID: user.ID, Now: now, Items: string(payload)}); err != nil {
					return err
				}
			}
		}
		if req.StatPages != nil {
			const (
				maxStatDuration  = 86400 * 365
				maxStatStartTime = float64(math.MaxInt64 / 2000)
				maxStatInt       = float64(int64(1) << 53)
			)
			type statPageItem struct {
				BookHash   string  `json:"book_hash"`
				Page       int64   `json:"page"`
				StartTime  int64   `json:"start_time"`
				Duration   int64   `json:"duration"`
				TotalPages int64   `json:"total_pages"`
				Ext        *string `json:"ext"`
				DeletedAt  *int64  `json:"deleted_at"`
			}
			var items []statPageItem
			seenKey := map[string]int{}
			var dupRows []db.UpsertStatPageParams
			for _, pg := range *req.StatPages {
				if pg.BookHash == "" ||
					!validStatFloat(pg.Page, maxStatInt) ||
					!validStatFloat(pg.StartTime, maxStatStartTime) ||
					!validStatFloat(pg.Duration, maxStatDuration) ||
					(pg.TotalPages != nil && !validStatFloat(*pg.TotalPages, maxStatInt)) {
					continue
				}
				item := statPageItem{
					BookHash: pg.BookHash, Page: int64(pg.Page), StartTime: int64(pg.StartTime),
					Duration: int64(pg.Duration), Ext: rawJSON(pg.Ext),
				}
				if pg.TotalPages != nil {
					item.TotalPages = int64(*pg.TotalPages)
				}
				if pg.DeletedAt != nil && *pg.DeletedAt != "" {
					if t, ok := parseISO(*pg.DeletedAt); ok {
						item.DeletedAt = &t
					}
				}
				if item.DeletedAt == nil && pg.DeletedAtMs != nil && *pg.DeletedAtMs != 0 {
					item.DeletedAt = new(*pg.DeletedAtMs)
				}
				key := item.BookHash + "|" + strconv.FormatInt(item.Page, 10) + "|" + strconv.FormatInt(item.StartTime, 10)
				if _, dup := seenKey[key]; dup {
					// Duplicate PK in one push: keep exact sequential upsert semantics
					// (duration-gated WHERE) for the repeats instead of batching them.
					dupRows = append(dupRows, db.UpsertStatPageParams{
						UserID: user.ID, BookHash: item.BookHash, Page: item.Page, StartTime: item.StartTime,
						Duration: item.Duration, TotalPages: item.TotalPages, Ext: item.Ext,
						UpdatedAt: now, DeletedAt: item.DeletedAt,
					})
					continue
				}
				seenKey[key] = len(items)
				items = append(items, item)
			}
			for start := 0; start < len(items); start += batch {
				payload, err := json.Marshal(items[start:min(start+batch, len(items))])
				if err != nil {
					return err
				}
				if err := q.BatchUpsertStatPages(ctx, db.BatchUpsertStatPagesParams{UserID: user.ID, Now: now, Items: string(payload)}); err != nil {
					return err
				}
			}
			for _, row := range dupRows {
				if err := q.UpsertStatPage(ctx, row); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return res, err
}

type sinceCursor struct {
	since          int64
	afterHash      string
	afterID        string
	afterPage      int64
	afterStartTime int64
}

func parseSinceCursor(raw, syncType string) (sinceCursor, error) {
	cur := sinceCursor{afterPage: -1, afterStartTime: -1}
	if raw == "" {
		return cur, Fail(http.StatusBadRequest, `"since" query parameter is required`)
	}
	tsRaw, rest, hasPipe := strings.Cut(raw, "|")
	if hasPipe && strings.TrimSpace(rest) == "" {
		return cur, Fail(http.StatusBadRequest, `Invalid "since" cursor`)
	}
	intPart, fracPart, hasDot := strings.Cut(tsRaw, ".")
	if intPart == "" || (hasDot && fracPart == "") {
		return cur, Fail(http.StatusBadRequest, `Invalid "since" timestamp`)
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return cur, Fail(http.StatusBadRequest, `Invalid "since" timestamp`)
		}
	}
	if hasDot {
		for i := 0; i < len(fracPart); i++ {
			if fracPart[i] != '0' {
				return cur, Fail(http.StatusBadRequest, `Invalid "since" timestamp`)
			}
		}
	}
	since, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil || since < 0 {
		return cur, Fail(http.StatusBadRequest, `Invalid "since" timestamp`)
	}
	cur.since = since
	if !hasPipe {
		return cur, nil
	}
	hashPart, tail, hasTail := strings.Cut(rest, "|")
	if strings.TrimSpace(hashPart) == "" {
		return cur, Fail(http.StatusBadRequest, `Invalid "since" cursor`)
	}
	cur.afterHash = hashPart
	if !hasTail {
		return cur, nil
	}
	if tail == "" {
		return cur, Fail(http.StatusBadRequest, `Invalid "since" cursor`)
	}
	if syncType == "stats" {
		pageStr, startStr, hasStart := strings.Cut(tail, "|")
		if !hasStart {
			return cur, Fail(http.StatusBadRequest, `Invalid "since" stats cursor`)
		}
		pg, err1 := strconv.ParseInt(pageStr, 10, 64)
		st, err2 := strconv.ParseInt(startStr, 10, 64)
		if err1 != nil || err2 != nil || pg < 0 || st < 0 {
			return cur, Fail(http.StatusBadRequest, `Invalid "since" stats cursor`)
		}
		cur.afterPage = pg
		cur.afterStartTime = st
		return cur, nil
	}
	cur.afterID = tail
	if pageStr, startStr, hasStart := strings.Cut(tail, "|"); hasStart {
		if pg, err1 := strconv.ParseInt(pageStr, 10, 64); err1 == nil && pg >= 0 {
			if st, err2 := strconv.ParseInt(startStr, 10, 64); err2 == nil && st >= 0 {
				cur.afterPage = pg
				cur.afterStartTime = st
			}
		}
	}
	return cur, nil
}

func validStatFloat(v, maxVal float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= maxVal
}

func lenDeref[T any](p *[]T) int {
	if p == nil {
		return 0
	}
	return len(*p)
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func pushBooks(ctx context.Context, q *db.Queries, user auth.User, in []model.ReadestBookIn, now, syncAt int64, touchedWorks map[string]bool) ([]string, error) {
	outHashes := make([]string, 0, len(in))
	var pending []*db.Book
	for start := 0; start < len(in); start += batch {
		chunk := in[start:min(start+batch, len(in))]
		hashes := make([]string, 0, len(chunk))
		for i := range chunk {
			if chunk[i].Hash != "" {
				hashes = append(hashes, chunk[i].Hash)
			}
		}
		if len(hashes) == 0 {
			continue
		}
		existing, err := q.GetBooksByHashes(ctx, db.GetBooksByHashesParams{UserID: user.ID, Hashes: hashes})
		if err != nil {
			return nil, err
		}
		server := make(map[string]*db.Book, len(existing))
		for i := range existing {
			server[existing[i].BookHash] = &existing[i]
		}
		libRows, err := q.GetLibraryBooksWithWorkByHashes(ctx, hashes)
		if err != nil {
			return nil, err
		}
		inLibrary := make(map[string]*db.GetLibraryBooksWithWorkByHashesRow, len(libRows))
		var chunkWorkIDs []string
		seenWorkID := make(map[string]bool, len(libRows))
		for i := range libRows {
			inLibrary[libRows[i].LibraryBook.Hash] = &libRows[i]
			wid := libRows[i].Work.ID
			if !seenWorkID[wid] && library.ReadestCanOpen(libRows[i].LibraryBook.Format) {
				seenWorkID[wid] = true
				chunkWorkIDs = append(chunkWorkIDs, wid)
			}
		}
		workStates := make(map[string]*db.UserWorkState, len(chunkWorkIDs))
		if len(chunkWorkIDs) > 0 {
			uwsRows, err := q.GetUserWorkStatesByWorks(ctx, db.GetUserWorkStatesByWorksParams{
				UserID:  user.ID,
				WorkIds: chunkWorkIDs,
			})
			if err != nil {
				return nil, err
			}
			for i := range uwsRows {
				workStates[uwsRows[i].WorkID] = &uwsRows[i]
			}
		}
		// Batch-load configs ONLY for library tombstones being resurrected in this chunk so dead pre-delete
		// progress cannot borrow resurrection UpdatedAt to outrank a newer book_configs.progress ([P0-3]).
		var reviveHashes []string
		for i := range chunk {
			h := chunk[i].Hash
			if h == "" {
				continue
			}
			st := server[h]
			if st != nil && st.DeletedAt != nil && truthyMs(chunk[i].DeletedAt) == nil && inLibrary[h] != nil {
				reviveHashes = append(reviveHashes, h)
			}
		}
		reviveCfgs := map[string]*db.BookConfig{}
		if len(reviveHashes) > 0 {
			cfgRows, err := q.GetConfigsByHashes(ctx, db.GetConfigsByHashesParams{
				UserID: user.ID,
				Hashes: uniqueStrings(reviveHashes),
			})
			if err != nil {
				return nil, err
			}
			for i := range cfgRows {
				reviveCfgs[cfgRows[i].BookHash] = &cfgRows[i]
			}
		}

		for i := range chunk {
			if chunk[i].Hash == "" {
				continue
			}
			client := bookFromWire(&chunk[i], user.ID, now)
			lw := inLibrary[client.BookHash]
			// ADR 0012 / [R1-6]: CBR files stay out of Readest `books` and never pollute work state.
			if (lw != nil && !library.ReadestCanOpen(lw.LibraryBook.Format)) || strings.EqualFold(client.Format, string(library.CBR)) {
				continue
			}
			if lw != nil {
				touchedWorks[lw.Work.ID] = true
			}
			stored := sanitizeBookClocks(server[client.BookHash], now, maxConfigFutureSkewMs, true)
			var write *db.Book
			resurrecting := stored != nil && stored.DeletedAt != nil && client.DeletedAt == nil &&
				rowClientIsNewer(client.UpdatedAt, client.DeletedAt, stored.UpdatedAt, stored.DeletedAt)
			if stored == nil || resurrecting {
				if stored == nil {
					client.UpdatedAt = new(now) // an insert is stamped now (Readest does the same)
				}
				if lw != nil {
					// Under ADR 0014 & [R1-2]: both fresh inserts and tombstone resurrections hydrate from a
					// clean work-backed base row (wiping pre-delete group/status clocks and seeding current uws).
					base := library.CleanSyncBaseRow(&lw.Work, &lw.LibraryBook, stored, workStates[lw.Work.ID], user.ID, now)
					if stored != nil {
						library.ReconcileRevivedTombstoneProgress(&base, stored, reviveCfgs[client.BookHash])
					}
					write = mergeBookAt(&client, &base, now)
					if write != nil {
						if write.Format == "" {
							write.Format = lw.LibraryBook.Format
						}
						if write.CreatedAt == nil {
							write.CreatedAt = base.CreatedAt
						}
					}
				} else if stored == nil {
					write = &client
				} else {
					write = mergeBookAt(&client, stored, now)
				}
			} else {
				write = mergeBookAt(&client, stored, now)
			}
			outHashes = append(outHashes, client.BookHash)
			if write == nil {
				continue
			}
			// A library book is always downloadable: a device that never uploaded it must not hide that.
			if lw != nil && write.UploadedAt == nil {
				write.UploadedAt = new(lw.LibraryBook.CreatedAt)
			}
			write.SyncedAt = syncAt
			pending = append(pending, write)
			server[write.BookHash] = write
			// An admin's metadata edit made in Readest becomes the work's metadata (locked) and propagates
			// to all other rows of the work (including the admin's own sibling format rows, [R1-3]).
			adminEdit := lw != nil && user.IsAdmin && ms(write.MetadataUpdatedAt) > lw.Work.UpdatedAt &&
				(stored == nil || stored.DeletedAt != nil || ms(write.MetadataUpdatedAt) > ms(stored.MetadataUpdatedAt))
			if adminEdit {
				// Admin metadata propagation reads/writes DB rows: flush pending first.
				if err := flushBookWrites(ctx, q, pending); err != nil {
					return nil, err
				}
				pending = nil
			}
			if adminEdit {
				var tags []string
				if write.Tags != nil {
					_ = json.Unmarshal([]byte(*write.Tags), &tags)
				}
				edit := library.ReadestEdit{Title: write.Title, Author: write.Author, Tags: tags}
				if write.Metadata != nil {
					edit.Metadata = json.RawMessage(*write.Metadata)
				}
				editClock := max(now, ms(write.MetadataUpdatedAt))
				if err := library.ApplyReadestEdit(ctx, q, write.BookHash, user.ID, edit, editClock); err != nil {
					return nil, err
				}
				updatedWork, err := q.GetWork(ctx, lw.Work.ID)
				if err != nil {
					return nil, err
				}
				var refreshHashes []string
				for h, entry := range inLibrary {
					if entry.Work.ID == lw.Work.ID {
						entry.Work = updatedWork
						refreshHashes = append(refreshHashes, h)
					}
				}
				if len(refreshHashes) > 0 {
					sibBooks, err := q.GetBooksByHashes(ctx, db.GetBooksByHashesParams{UserID: user.ID, Hashes: refreshHashes})
					if err != nil {
						return nil, err
					}
					for j := range sibBooks {
						server[sibBooks[j].BookHash] = &sibBooks[j]
					}
				}
			}
		}
		if err := flushBookWrites(ctx, q, pending); err != nil {
			return nil, err
		}
		pending = nil
	}
	return outHashes, nil
}

func pushConfigs(ctx context.Context, q *db.Queries, userID string, in []model.ReadestConfigIn, now, syncAt int64, touchedWorks map[string]bool, res *model.ReadestPushResponse) error {
	type writtenConfig struct {
		cfg            db.BookConfig
		hadPriorConfig bool
	}
	var written []writtenConfig
	var pendingConfigs []db.BookConfig
	var changedHashes []string
	seenChanged := map[string]bool{}
	markChanged := func(h string) {
		if h != "" && !seenChanged[h] {
			seenChanged[h] = true
			changedHashes = append(changedHashes, h)
		}
	}
	for start := 0; start < len(in); start += batch {
		chunk := in[start:min(start+batch, len(in))]
		hashes := make([]string, 0, len(chunk))
		for i := range chunk {
			hashes = append(hashes, chunk[i].BookHash)
		}
		existing, err := q.GetConfigsByHashes(ctx, db.GetConfigsByHashesParams{UserID: userID, Hashes: hashes})
		if err != nil {
			return err
		}
		server := make(map[string]*db.BookConfig, len(existing))
		for i := range existing {
			server[existing[i].BookHash] = &existing[i]
		}
		for i := range chunk {
			if chunk[i].BookHash == "" {
				continue
			}
			client, om := configFromWire(&chunk[i], userID, now)
			stored := sanitizeConfigClocks(server[client.BookHash], now, maxConfigFutureSkewMs, true)
			hadPrior := stored != nil && stored.DeletedAt == nil
			var write *db.BookConfig
			if stored == nil {
				// A pack-only seed (updatedAt 0) must not outrank the reader's saved position: keep it at 1 ms.
				// Preserve positive client UpdatedAt (clamped) so stale offline configs cannot outrank newer books.
				stamp := now
				if chunk[i].UpdatedAt != nil && *chunk[i].UpdatedAt == 0 && client.TtsPacks != nil {
					stamp = 1
				} else if chunk[i].UpdatedAt != nil && *chunk[i].UpdatedAt > 0 && client.UpdatedAt != nil {
					stamp = *client.UpdatedAt
				}
				client.UpdatedAt, client.CreatedAt = new(stamp), new(now)
				write = &client
			} else {
				write = mergeConfig(&client, stored, om)
			}
			if write == nil {
				res.Configs = append(res.Configs, configRow(stored))
				continue
			}
			pendingConfigs = append(pendingConfigs, *write)
			server[write.BookHash] = write
			res.Configs = append(res.Configs, configRow(write))
			written = append(written, writtenConfig{cfg: *write, hadPriorConfig: hadPrior})
			if _, _, ok := library.ValidProgress2Tuple(write.Progress); ok || write.DeletedAt != nil {
				markChanged(write.BookHash)
			}
		}
	}
	if err := flushConfigWrites(ctx, q, pendingConfigs); err != nil {
		return err
	}
	// Piggyback reading progress onto the books row so other devices' library views refresh; never
	// downgrade a newer books row backward when config.updated_at < books.updated_at.
	booksByHash := map[string]*db.Book{}
	if len(written) > 0 {
		wHashes := make([]string, 0, len(written))
		for i := range written {
			wHashes = append(wHashes, written[i].cfg.BookHash)
		}
		uniqW := uniqueStrings(wHashes)
		for start := 0; start < len(uniqW); start += batch {
			bRows, err := q.GetBooksByHashes(ctx, db.GetBooksByHashesParams{
				UserID: userID,
				Hashes: uniqW[start:min(start+batch, len(uniqW))],
			})
			if err != nil {
				return err
			}
			for j := range bRows {
				booksByHash[bRows[j].BookHash] = &bRows[j]
			}
		}
	}
	type progressPatch struct {
		Progress           string  `json:"progress"`
		UpdatedAt          *int64  `json:"updated_at"`
		AllowExpectedMatch int64   `json:"allow_expected_match"`
		ExpectedProgress   *string `json:"expected_progress"`
	}
	var progressBatchOrder []string
	progressBatch := map[string]progressPatch{}
	for i := range written {
		c := &written[i].cfg
		if c.DeletedAt != nil || c.Progress == nil || c.UpdatedAt == nil {
			continue
		}
		p, _, ok := library.ValidProgress2Tuple(c.Progress)
		if !ok {
			continue
		}
		var expectedProg *string
		var allowExpected int64
		if b := booksByHash[c.BookHash]; b != nil && b.DeletedAt == nil && b.UpdatedAt != nil && *c.UpdatedAt < *b.UpdatedAt {
			bPair, _, bOK := library.ValidProgress2Tuple(b.Progress)
			if !bOK || (written[i].hadPriorConfig && p[0]/p[1] > bPair[0]/bPair[1]) {
				expectedProg = b.Progress
				allowExpected = 1
			} else {
				continue
			}
		}
		if _, exists := progressBatch[c.BookHash]; !exists {
			progressBatchOrder = append(progressBatchOrder, c.BookHash)
		}
		progressBatch[c.BookHash] = progressPatch{
			Progress:           *jsonText(p),
			UpdatedAt:          c.UpdatedAt,
			AllowExpectedMatch: allowExpected,
			ExpectedProgress:   expectedProg,
		}
		markChanged(c.BookHash)
	}
	for start := 0; start < len(progressBatchOrder); start += batch {
		chunkKeys := progressBatchOrder[start:min(start+batch, len(progressBatchOrder))]
		chunk := make(map[string]progressPatch, len(chunkKeys))
		for _, k := range chunkKeys {
			chunk[k] = progressBatch[k]
		}
		payload, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		if err := q.BatchSetBookProgressIfOlder(ctx, db.BatchSetBookProgressIfOlderParams{
			Items:    string(payload),
			SyncedAt: syncAt,
			UserID:   userID,
		}); err != nil {
			return err
		}
	}
	for start := 0; start < len(changedHashes); start += batch {
		lbs, err := q.GetLibraryBooksByHashes(ctx, changedHashes[start:min(start+batch, len(changedHashes))])
		if err != nil {
			return err
		}
		for i := range lbs {
			if library.ReadestCanOpen(lbs[i].Format) {
				touchedWorks[lbs[i].WorkID] = true
			}
		}
	}
	return nil
}

func pushNotes(ctx context.Context, q *db.Queries, userID string, in []model.ReadestNoteIn, now int64, res *model.ReadestPushResponse) error {
	var pendingNotes []db.BookNote
	for start := 0; start < len(in); start += batch {
		chunk := in[start:min(start+batch, len(in))]
		ids := make([]string, 0, len(chunk))
		for i := range chunk {
			ids = append(ids, chunk[i].Id)
		}
		existing, err := q.GetNotesByIDs(ctx, db.GetNotesByIDsParams{UserID: userID, Ids: ids})
		if err != nil {
			return err
		}
		server := map[string]*db.BookNote{}
		var withMeta []db.BookNote
		for i := range existing {
			server[existing[i].BookHash+"|"+existing[i].ID] = &existing[i]
			if str(existing[i].MetaHash) != "" {
				withMeta = append(withMeta, existing[i])
			}
		}
		// The same note may live under another copy of the book (meta_hash bridges them).
		otherCopies := map[string]*db.BookNote{}
		for _, n := range dedupeNotes(withMeta, func(n *db.BookNote) string { return n.ID + "|" + str(n.MetaHash) }) {
			otherCopies[n.ID+"|"+str(n.MetaHash)] = sanitizeNoteClocks(&n, now, maxConfigFutureSkewMs, true)
		}
		for i := range chunk {
			if chunk[i].BookHash == "" || chunk[i].Id == "" {
				continue
			}
			client, om := noteFromWire(&chunk[i], userID, now)
			stored := sanitizeNoteClocks(server[client.BookHash+"|"+client.ID], now, maxConfigFutureSkewMs, true)
			var write *db.BookNote
			if stored == nil {
				if cp := otherCopies[client.ID+"|"+str(client.MetaHash)]; cp != nil && !outranksCopy(&client, cp) {
					res.Notes = append(res.Notes, noteRow(cp))
					continue
				}
				client.UpdatedAt = new(now)
				write = &client
			} else {
				write = mergeNote(&client, stored, om)
			}
			if write == nil {
				res.Notes = append(res.Notes, noteRow(stored))
				continue
			}
			pendingNotes = append(pendingNotes, *write)
			server[write.BookHash+"|"+write.ID] = write
			res.Notes = append(res.Notes, noteRow(write))
		}
	}
	return flushNoteWrites(ctx, q, pendingNotes)
}

// F-36 batch flush helpers: merged rows are collected during the per-row CRDT merge
// (which stays sequential in memory) and written with one json_each upsert per 500
// rows, instead of ~11k individually-parsed statements holding the single writer.

type bookBatchItem struct {
	UserID                 string  `json:"user_id"`
	BookHash               string  `json:"book_hash"`
	MetaHash               *string `json:"meta_hash"`
	Format                 string  `json:"format"`
	Title                  string  `json:"title"`
	SourceTitle            *string `json:"source_title"`
	OriginalFilename       *string `json:"original_filename"`
	Author                 string  `json:"author"`
	GroupID                *string `json:"group_id"`
	GroupName              *string `json:"group_name"`
	GroupUpdatedAt         *int64  `json:"group_updated_at"`
	Tags                   *string `json:"tags"`
	Progress               *string `json:"progress"`
	ReadingStatus          *string `json:"reading_status"`
	ReadingStatusUpdatedAt *int64  `json:"reading_status_updated_at"`
	CoverHash              *string `json:"cover_hash"`
	CoverUpdatedAt         *int64  `json:"cover_updated_at"`
	PageCount              *int64  `json:"page_count"`
	Metadata               *string `json:"metadata"`
	MetadataUpdatedAt      *int64  `json:"metadata_updated_at"`
	CreatedAt              *int64  `json:"created_at"`
	UpdatedAt              *int64  `json:"updated_at"`
	DeletedAt              *int64  `json:"deleted_at"`
	UploadedAt             *int64  `json:"uploaded_at"`
	SyncedAt               int64   `json:"synced_at"`
}

func flushBookWrites(ctx context.Context, q *db.Queries, pending []*db.Book) error {
	if len(pending) == 0 {
		return nil
	}
	// Last write per hash wins (full-row upsert); synced_at is bumped by the number
	// of collapsed writes to match sequential MAX(now, synced_at+1) behaviour.
	byHash := make(map[string]*bookBatchItem, len(pending))
	var order []string
	for _, b := range pending {
		if item, ok := byHash[b.BookHash]; ok {
			synced := max(b.SyncedAt, item.SyncedAt+1)
			*item = bookBatchItem{
				UserID: b.UserID, BookHash: b.BookHash, MetaHash: b.MetaHash, Format: b.Format, Title: b.Title,
				SourceTitle: b.SourceTitle, OriginalFilename: b.OriginalFilename, Author: b.Author,
				GroupID: b.GroupID, GroupName: b.GroupName, GroupUpdatedAt: b.GroupUpdatedAt, Tags: b.Tags,
				Progress: b.Progress, ReadingStatus: b.ReadingStatus, ReadingStatusUpdatedAt: b.ReadingStatusUpdatedAt,
				CoverHash: b.CoverHash, CoverUpdatedAt: b.CoverUpdatedAt, PageCount: b.PageCount,
				Metadata: b.Metadata, MetadataUpdatedAt: b.MetadataUpdatedAt, CreatedAt: b.CreatedAt,
				UpdatedAt: b.UpdatedAt, DeletedAt: b.DeletedAt, UploadedAt: b.UploadedAt, SyncedAt: synced,
			}
			continue
		}
		byHash[b.BookHash] = &bookBatchItem{
			UserID: b.UserID, BookHash: b.BookHash, MetaHash: b.MetaHash, Format: b.Format, Title: b.Title,
			SourceTitle: b.SourceTitle, OriginalFilename: b.OriginalFilename, Author: b.Author,
			GroupID: b.GroupID, GroupName: b.GroupName, GroupUpdatedAt: b.GroupUpdatedAt, Tags: b.Tags,
			Progress: b.Progress, ReadingStatus: b.ReadingStatus, ReadingStatusUpdatedAt: b.ReadingStatusUpdatedAt,
			CoverHash: b.CoverHash, CoverUpdatedAt: b.CoverUpdatedAt, PageCount: b.PageCount,
			Metadata: b.Metadata, MetadataUpdatedAt: b.MetadataUpdatedAt, CreatedAt: b.CreatedAt,
			UpdatedAt: b.UpdatedAt, DeletedAt: b.DeletedAt, UploadedAt: b.UploadedAt, SyncedAt: b.SyncedAt,
		}
		order = append(order, b.BookHash)
	}
	items := make([]bookBatchItem, 0, len(order))
	for _, h := range order {
		items = append(items, *byHash[h])
	}
	for start := 0; start < len(items); start += batch {
		payload, err := json.Marshal(items[start:min(start+batch, len(items))])
		if err != nil {
			return err
		}
		if err := q.BatchUpsertBooks(ctx, string(payload)); err != nil {
			return err
		}
	}
	return nil
}

type configBatchItem struct {
	UserID       string  `json:"user_id"`
	BookHash     string  `json:"book_hash"`
	MetaHash     *string `json:"meta_hash"`
	Location     *string `json:"location"`
	Xpointer     *string `json:"xpointer"`
	Progress     *string `json:"progress"`
	RsvpPosition *string `json:"rsvp_position"`
	SearchConfig *string `json:"search_config"`
	ViewSettings *string `json:"view_settings"`
	TtsPacks     *string `json:"tts_packs"`
	CreatedAt    *int64  `json:"created_at"`
	UpdatedAt    *int64  `json:"updated_at"`
	DeletedAt    *int64  `json:"deleted_at"`
}

func flushConfigWrites(ctx context.Context, q *db.Queries, pending []db.BookConfig) error {
	if len(pending) == 0 {
		return nil
	}
	byHash := make(map[string]configBatchItem, len(pending))
	var order []string
	for i := range pending {
		c := &pending[i]
		if _, ok := byHash[c.BookHash]; !ok {
			order = append(order, c.BookHash)
		}
		byHash[c.BookHash] = configBatchItem{
			UserID: c.UserID, BookHash: c.BookHash, MetaHash: c.MetaHash, Location: c.Location,
			Xpointer: c.Xpointer, Progress: c.Progress, RsvpPosition: c.RsvpPosition,
			SearchConfig: c.SearchConfig, ViewSettings: c.ViewSettings, TtsPacks: c.TtsPacks,
			CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, DeletedAt: c.DeletedAt,
		}
	}
	items := make([]configBatchItem, 0, len(order))
	for _, h := range order {
		items = append(items, byHash[h])
	}
	for start := 0; start < len(items); start += batch {
		payload, err := json.Marshal(items[start:min(start+batch, len(items))])
		if err != nil {
			return err
		}
		if err := q.BatchUpsertConfigs(ctx, string(payload)); err != nil {
			return err
		}
	}
	return nil
}

type noteBatchItem struct {
	UserID     string   `json:"user_id"`
	BookHash   string   `json:"book_hash"`
	ID         string   `json:"id"`
	MetaHash   *string  `json:"meta_hash"`
	Type       *string  `json:"type"`
	Cfi        *string  `json:"cfi"`
	Xpointer0  *string  `json:"xpointer0"`
	Xpointer1  *string  `json:"xpointer1"`
	Page       *float64 `json:"page"`
	Text       *string  `json:"text"`
	Style      *string  `json:"style"`
	Color      *string  `json:"color"`
	Note       *string  `json:"note"`
	Global     *int64   `json:"global"`
	Ink        *string  `json:"ink"`
	Crosspoint *string  `json:"crosspoint"`
	CreatedAt  *int64   `json:"created_at"`
	UpdatedAt  *int64   `json:"updated_at"`
	DeletedAt  *int64   `json:"deleted_at"`
}

func flushNoteWrites(ctx context.Context, q *db.Queries, pending []db.BookNote) error {
	if len(pending) == 0 {
		return nil
	}
	byKey := make(map[string]noteBatchItem, len(pending))
	var order []string
	for i := range pending {
		n := &pending[i]
		k := n.BookHash + "|" + n.ID
		if _, ok := byKey[k]; !ok {
			order = append(order, k)
		}
		byKey[k] = noteBatchItem{
			UserID: n.UserID, BookHash: n.BookHash, ID: n.ID, MetaHash: n.MetaHash, Type: n.Type,
			Cfi: n.Cfi, Xpointer0: n.Xpointer0, Xpointer1: n.Xpointer1, Page: n.Page, Text: n.Text,
			Style: n.Style, Color: n.Color, Note: n.Note, Global: n.Global, Ink: n.Ink,
			Crosspoint: n.Crosspoint, CreatedAt: n.CreatedAt, UpdatedAt: n.UpdatedAt, DeletedAt: n.DeletedAt,
		}
	}
	items := make([]noteBatchItem, 0, len(order))
	for _, k := range order {
		items = append(items, byKey[k])
	}
	for start := 0; start < len(items); start += batch {
		payload, err := json.Marshal(items[start:min(start+batch, len(items))])
		if err != nil {
			return err
		}
		if err := q.BatchUpsertNotes(ctx, string(payload)); err != nil {
			return err
		}
	}
	return nil
}
