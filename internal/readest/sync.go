package readest

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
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
	// Limit bounds the page size for books (`type=books` or unfiltered) and stat_pages (`type=stats` or
	// unfiltered); configs and notes are always returned in full for the requested `since` cursor.
	Limit int
}

// Pull returns rows changed since the cursor.
func (s *Sync) Pull(ctx context.Context, userID string, p PullParams) (model.ReadestPullResponse, error) {
	res := model.ReadestPullResponse{
		Books: []model.ReadestBookRow{}, Configs: []model.ReadestConfigRow{}, Notes: []model.ReadestNoteRow{},
		StatBooks: []model.ReadestStatBook{}, StatPages: []model.ReadestStatPage{},
	}
	since, err := parseSinceCursor(p.Since)
	if err != nil {
		return res, err
	}
	var book, meta any
	if p.Book != "" {
		book = p.Book
	}
	if p.MetaHash != "" {
		meta = p.MetaHash
	}
	q := s.st.Q

	if p.Type == "" || p.Type == "books" {
		var rows []db.Book
		if p.Limit > 0 {
			rows, err = q.PullBooksPage(ctx, db.PullBooksPageParams{UserID: userID, Since: since, Book: book, Meta: meta, Lim: int64(p.Limit)})
			if err == nil && len(rows) == p.Limit {
				// Complete the page to its trailing synced_at so a strict `> cursor` skips nothing.
				var extra []db.Book
				extra, err = q.BooksAtSyncedAt(ctx, db.BooksAtSyncedAtParams{UserID: userID, SyncedAt: rows[len(rows)-1].SyncedAt, Book: book, Meta: meta})
				seen := map[string]bool{}
				for _, r := range rows {
					seen[r.BookHash] = true
				}
				for _, r := range extra {
					if !seen[r.BookHash] {
						rows = append(rows, r)
					}
				}
			}
		} else {
			rows, err = q.PullBooks(ctx, db.PullBooksParams{UserID: userID, Since: since, Book: book, Meta: meta})
		}
		if err != nil {
			return res, err
		}
		for i := range rows {
			res.Books = append(res.Books, bookRow(&rows[i]))
		}
		// Readest's hotfix for its initial-sync race: an empty first pull carries one deleted dummy book.
		if len(res.Books) == 0 && since < 1000 {
			now := time.Now().UnixMilli()
			dummy := db.Book{UserID: userID, BookHash: "00000000000000000000000000000000", Format: "EPUB", Title: "Dummy Book",
				CreatedAt: &now, UpdatedAt: &now, DeletedAt: &now, SyncedAt: now}
			res.Books = append(res.Books, bookRow(&dummy))
		}
	}
	if p.Type == "" || p.Type == "configs" {
		rows, err := q.PullConfigs(ctx, db.PullConfigsParams{UserID: userID, Since: new(since), Book: book, Meta: meta})
		if err != nil {
			return res, err
		}
		for i := range rows {
			res.Configs = append(res.Configs, configRow(&rows[i]))
		}
	}
	if p.Type == "" || p.Type == "notes" {
		rows, err := q.PullNotes(ctx, db.PullNotesParams{UserID: userID, Since: new(since), Book: book, Meta: meta})
		if err != nil {
			return res, err
		}
		rows = dedupeNotes(rows, func(n *db.BookNote) string { return n.ID })
		for i := range rows {
			res.Notes = append(res.Notes, noteRow(&rows[i]))
		}
	}
	if p.Type == "" || p.Type == "stats" {
		if err := s.pullStats(ctx, userID, since, book, p.Limit, &res); err != nil {
			return res, err
		}
	}
	return res, nil
}

func (s *Sync) pullStats(ctx context.Context, userID string, since int64, book any, limit int, res *model.ReadestPullResponse) error {
	q := s.st.Q
	statBooks, err := q.PullStatBooks(ctx, db.PullStatBooksParams{UserID: userID, UpdatedAt: since})
	if err != nil {
		return err
	}
	var pages []db.StatPage
	if limit > 0 {
		pages, err = q.PullStatPagesPage(ctx, db.PullStatPagesPageParams{UserID: userID, Since: since, Book: book, Lim: int64(limit)})
		if err == nil && len(pages) == limit {
			var extra []db.StatPage
			extra, err = q.StatPagesAt(ctx, db.StatPagesAtParams{UserID: userID, UpdatedAt: pages[len(pages)-1].UpdatedAt, Book: book})
			type key struct {
				h    string
				p, t int64
			}
			seen := map[key]bool{}
			for _, r := range pages {
				seen[key{r.BookHash, r.Page, r.StartTime}] = true
			}
			for _, r := range extra {
				if !seen[key{r.BookHash, r.Page, r.StartTime}] {
					pages = append(pages, r)
				}
			}
		}
	} else {
		pages, err = q.PullStatPages(ctx, db.PullStatPagesParams{UserID: userID, Since: since, Book: book})
	}
	if err != nil {
		return err
	}
	byHash := map[string]db.StatBook{}
	order := []string{}
	for _, b := range statBooks {
		byHash[b.BookHash] = b
		order = append(order, b.BookHash)
	}
	// Cross-device reading stats deletion (Readest v0.12.26, #7494/#7664): flag every page event of a deleted
	// book whose start_time*1000 < deleted_at, and merge any deletion committed after the PullStatBooks read.
	deletedAt := map[string]int64{}
	deletions, err := q.DeletedStatBooks(ctx, userID)
	if err != nil {
		return err
	}
	for _, d := range deletions {
		deletedAt[d.BookHash] = ms(d.DeletedAt)
		if d.UpdatedAt > since {
			if _, ok := byHash[d.BookHash]; !ok {
				order = append(order, d.BookHash)
			}
			byHash[d.BookHash] = d
		}
	}
	for _, h := range order {
		b := byHash[h]
		res.StatBooks = append(res.StatBooks, statBookRow(&b))
	}
	for i := range pages {
		p := &pages[i]
		if at, ok := deletedAt[p.BookHash]; ok && p.StartTime*1000 < at {
			if p.DeletedAt == nil || at > *p.DeletedAt {
				p.DeletedAt = new(at)
			}
		}
		res.StatPages = append(res.StatPages, statPageRow(p))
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
	now := time.Now().UnixMilli()
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		touchedWorks := map[string]bool{}
		var outBookHashes []string
		// Phase 1: Merge and persist incoming books and configs, recording touched work IDs.
		if req.Books != nil {
			var err error
			outBookHashes, err = pushBooks(ctx, q, user, *req.Books, now, touchedWorks)
			if err != nil {
				return err
			}
		}
		if req.Configs != nil {
			if err := pushConfigs(ctx, q, user.ID, *req.Configs, now, touchedWorks, &res); err != nil {
				return err
			}
		}
		// Phase 2: Converge work-level shelf, reading status, and pure reading progress across touched works.
		if len(touchedWorks) > 0 {
			workIDs := make([]string, 0, len(touchedWorks))
			for wid := range touchedWorks {
				workIDs = append(workIDs, wid)
			}
			if err := library.SyncWorkStatesTx(ctx, q, user.ID, workIDs, now); err != nil {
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
			for _, b := range *req.StatBooks {
				if b.BookHash == "" {
					continue
				}
				title, authors := sanitizeStr(b.Title), sanitizeStr(b.Authors)
				var err error
				if (b.DeletedAt != nil && *b.DeletedAt != "") || (b.DeletedAtMs != nil && *b.DeletedAtMs != 0) {
					err = q.DeleteStatBook(ctx, db.DeleteStatBookParams{UserID: user.ID, BookHash: b.BookHash, Title: title, Authors: authors, Now: now})
				} else {
					err = q.UpsertStatBook(ctx, db.UpsertStatBookParams{UserID: user.ID, BookHash: b.BookHash, Title: title, Authors: authors, UpdatedAt: now})
				}
				if err != nil {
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
			for _, p := range *req.StatPages {
				if p.BookHash == "" ||
					!validStatFloat(p.Page, maxStatInt) ||
					!validStatFloat(p.StartTime, maxStatStartTime) ||
					!validStatFloat(p.Duration, maxStatDuration) ||
					(p.TotalPages != nil && !validStatFloat(*p.TotalPages, maxStatInt)) {
					continue
				}
				row := db.UpsertStatPageParams{
					UserID: user.ID, BookHash: p.BookHash, Page: int64(p.Page), StartTime: int64(p.StartTime),
					Duration: int64(p.Duration), Ext: rawJSON(p.Ext), UpdatedAt: now,
				}
				if p.TotalPages != nil {
					row.TotalPages = int64(*p.TotalPages)
				}
				if p.DeletedAt != nil && *p.DeletedAt != "" {
					if t, ok := parseISO(*p.DeletedAt); ok {
						row.DeletedAt = &t
					}
				}
				if row.DeletedAt == nil && p.DeletedAtMs != nil && *p.DeletedAtMs != 0 {
					row.DeletedAt = new(*p.DeletedAtMs)
				}
				if err := q.UpsertStatPage(ctx, row); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return res, err
}

func parseSinceCursor(raw string) (int64, error) {
	if raw == "" {
		return 0, Fail(http.StatusBadRequest, `"since" query parameter is required`)
	}
	intPart, fracPart, hasDot := strings.Cut(raw, ".")
	if intPart == "" || (hasDot && fracPart == "") {
		return 0, Fail(http.StatusBadRequest, `Invalid "since" timestamp`)
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return 0, Fail(http.StatusBadRequest, `Invalid "since" timestamp`)
		}
	}
	if hasDot {
		for i := 0; i < len(fracPart); i++ {
			if fracPart[i] != '0' {
				return 0, Fail(http.StatusBadRequest, `Invalid "since" timestamp`)
			}
		}
	}
	since, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil || since < 0 {
		return 0, Fail(http.StatusBadRequest, `Invalid "since" timestamp`)
	}
	return since, nil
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

func pushBooks(ctx context.Context, q *db.Queries, user auth.User, in []model.ReadestBookIn, now int64, touchedWorks map[string]bool) ([]string, error) {
	outHashes := make([]string, 0, len(in))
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
			if stored == nil || (stored.DeletedAt != nil && client.DeletedAt == nil) {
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
			write.SyncedAt = now
			if err := q.UpsertBook(ctx, library.ToUpsertBookParams(write)); err != nil {
				return nil, err
			}
			server[write.BookHash] = write
			// An admin's metadata edit made in Readest becomes the work's metadata (locked) and propagates
			// to all other rows of the work (including the admin's own sibling format rows, [R1-3]).
			if lw != nil && user.IsAdmin && ms(write.MetadataUpdatedAt) > lw.Work.UpdatedAt &&
				(stored == nil || stored.DeletedAt != nil || ms(write.MetadataUpdatedAt) > ms(stored.MetadataUpdatedAt)) {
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
	}
	return outHashes, nil
}

func pushConfigs(ctx context.Context, q *db.Queries, userID string, in []model.ReadestConfigIn, now int64, touchedWorks map[string]bool, res *model.ReadestPushResponse) error {
	type writtenConfig struct {
		cfg            db.BookConfig
		hadPriorConfig bool
	}
	var written []writtenConfig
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
			stored := server[client.BookHash]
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
			if err := q.UpsertConfig(ctx, db.UpsertConfigParams{
				UserID: write.UserID, BookHash: write.BookHash, MetaHash: write.MetaHash, Location: write.Location,
				Xpointer: write.Xpointer, Progress: write.Progress, RsvpPosition: write.RsvpPosition,
				SearchConfig: write.SearchConfig, ViewSettings: write.ViewSettings, TtsPacks: write.TtsPacks,
				CreatedAt: write.CreatedAt, UpdatedAt: write.UpdatedAt, DeletedAt: write.DeletedAt,
			}); err != nil {
				return err
			}
			server[write.BookHash] = write
			res.Configs = append(res.Configs, configRow(write))
			written = append(written, writtenConfig{cfg: *write, hadPriorConfig: hadPrior})
			if _, _, ok := library.ValidProgress2Tuple(write.Progress); ok || write.DeletedAt != nil {
				markChanged(write.BookHash)
			}
		}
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
		if err := q.SetBookProgressIfOlder(ctx, db.SetBookProgressIfOlderParams{
			Progress:           jsonText(p),
			UpdatedAt:          c.UpdatedAt,
			SyncedAt:           now,
			UserID:             userID,
			BookHash:           c.BookHash,
			AllowExpectedMatch: allowExpected,
			ExpectedProgress:   expectedProg,
		}); err != nil {
			return err
		}
		markChanged(c.BookHash)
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
			otherCopies[n.ID+"|"+str(n.MetaHash)] = &n
		}
		for i := range chunk {
			if chunk[i].BookHash == "" || chunk[i].Id == "" {
				continue
			}
			client, om := noteFromWire(&chunk[i], userID, now)
			stored := server[client.BookHash+"|"+client.ID]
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
			if err := q.UpsertNote(ctx, db.UpsertNoteParams{
				UserID: write.UserID, BookHash: write.BookHash, ID: write.ID, MetaHash: write.MetaHash, Type: write.Type,
				Cfi: write.Cfi, Xpointer0: write.Xpointer0, Xpointer1: write.Xpointer1, Page: write.Page, Text: write.Text,
				Style: write.Style, Color: write.Color, Note: write.Note, Global: write.Global, Ink: write.Ink,
				Crosspoint: write.Crosspoint, CreatedAt: write.CreatedAt, UpdatedAt: write.UpdatedAt, DeletedAt: write.DeletedAt,
			}); err != nil {
				return err
			}
			server[write.BookHash+"|"+write.ID] = write
			res.Notes = append(res.Notes, noteRow(write))
		}
	}
	return nil
}
