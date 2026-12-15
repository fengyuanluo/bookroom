package library

import (
	"cmp"
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"

	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

// ValidProgress2Tuple parses raw JSON as a Readest `[current, total]` 2-tuple where `current >= 0` and `total > 0`.
func ValidProgress2Tuple(raw *string) (pair []float64, canonical string, ok bool) {
	if raw == nil || *raw == "" {
		return nil, "", false
	}
	var p []float64
	if err := json.Unmarshal([]byte(*raw), &p); err != nil || len(p) != 2 {
		return nil, "", false
	}
	if math.IsNaN(p[0]) || math.IsInf(p[0], 0) || math.IsNaN(p[1]) || math.IsInf(p[1], 0) || p[0] < 0 || p[1] <= 0 {
		return nil, "", false
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, "", false
	}
	return p, string(b), true
}

func copyInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// EffectiveFileReading computes the single-file effective progress and pure reading timestamp:
//   - When `cfgDeletedAt != nil && *cfgDeletedAt >= msPtr(bUpdatedAt)`, the file's reading config was
//     explicitly deleted/cleared and does not compete (allowing work progress to fall back to the next format);
//   - When `cfgDeletedAt == nil` and `cfgProgress` is a valid 2-tuple, `cPair + cfgUpdatedAt` wins whenever
//     `bProgress` is absent/invalid, equal (`bJSON == cJSON`, shielding against tag/shelf `books.updated_at`
//     edits), or not strictly newer (`cfgUpdatedAt >= bUpdatedAt`);
//   - Only when `bProgress` holds a distinct valid 2-tuple with `bUpdatedAt > cfgUpdatedAt` (or `cfgProgress`
//     is absent/deleted earlier) does `bPair + bUpdatedAt` win.
func EffectiveFileReading(bProgress *string, bUpdatedAt *int64, cfgProgress *string, cfgUpdatedAt, cfgDeletedAt *int64) (pair []float64, progressJSON string, readAt *int64, ok bool) {
	if cfgDeletedAt != nil {
		if *cfgDeletedAt >= msPtr(bUpdatedAt) {
			return nil, "", nil, false
		}
		bPair, bJSON, bOK := ValidProgress2Tuple(bProgress)
		if !bOK {
			return nil, "", nil, false
		}
		return bPair, bJSON, copyInt64Ptr(bUpdatedAt), true
	}

	bPair, bJSON, bOK := ValidProgress2Tuple(bProgress)
	cPair, cJSON, cOK := ValidProgress2Tuple(cfgProgress)
	if !bOK && !cOK {
		return nil, "", nil, false
	}
	if cOK && (!bOK || bJSON == cJSON || msPtr(cfgUpdatedAt) >= msPtr(bUpdatedAt)) {
		if cfgUpdatedAt != nil {
			readAt = copyInt64Ptr(cfgUpdatedAt)
		} else {
			readAt = copyInt64Ptr(bUpdatedAt)
		}
		return cPair, cJSON, readAt, true
	}
	return bPair, bJSON, copyInt64Ptr(bUpdatedAt), true
}

// ReconcileRevivedTombstoneProgress prevents stale pre-delete `tombstoned.Progress` from borrowing a newer
// resurrection `UpdatedAt` timestamp to outrank a fresher `book_configs.progress` or resurrect a deleted config.
func ReconcileRevivedTombstoneProgress(base, tombstoned *db.Book, cfg *db.BookConfig) {
	if base == nil || tombstoned == nil || cfg == nil {
		return
	}
	if cfg.DeletedAt != nil && *cfg.DeletedAt >= msPtr(tombstoned.UpdatedAt) {
		base.Progress = nil
		return
	}
	if cfg.DeletedAt == nil {
		if _, cJSON, ok := ValidProgress2Tuple(cfg.Progress); ok && msPtr(cfg.UpdatedAt) >= msPtr(tombstoned.UpdatedAt) {
			base.Progress = &cJSON
		}
	}
}

// ToUpsertBookParams maps a `db.Book` row to `db.UpsertBookParams`.
func ToUpsertBookParams(b *db.Book) db.UpsertBookParams {
	return db.UpsertBookParams{
		UserID: b.UserID, BookHash: b.BookHash, MetaHash: b.MetaHash, Format: b.Format, Title: b.Title,
		SourceTitle: b.SourceTitle, OriginalFilename: b.OriginalFilename, Author: b.Author, GroupID: b.GroupID,
		GroupName: b.GroupName, GroupUpdatedAt: b.GroupUpdatedAt, Tags: b.Tags, Progress: b.Progress,
		ReadingStatus: b.ReadingStatus, ReadingStatusUpdatedAt: b.ReadingStatusUpdatedAt, CoverHash: b.CoverHash,
		CoverUpdatedAt: b.CoverUpdatedAt, PageCount: b.PageCount, Metadata: b.Metadata,
		MetadataUpdatedAt: b.MetadataUpdatedAt, CreatedAt: b.CreatedAt, UpdatedAt: b.UpdatedAt, DeletedAt: b.DeletedAt,
		UploadedAt: b.UploadedAt, SyncedAt: b.SyncedAt,
	}
}

// SyncWorkStateTx deterministically converges `user_work_states(userID, workID)` from all live Readest
// `books` rows (and `book_configs` clocks) of the work, and propagates the winning shelf & reading
// status back to sibling live `books` rows (advancing `synced_at` ONLY when values or clocks actually change).
// When the user has zero live non-CBR `books` rows for the work, `user_work_states(userID, workID)` is deleted.
func SyncWorkStateTx(ctx context.Context, q *db.Queries, userID, workID string, now int64) error {
	if userID == "" || workID == "" {
		return nil
	}
	return SyncWorkStatesTx(ctx, q, userID, []string{workID}, now)
}

// SyncWorkStatesTx batch-converges `user_work_states` for multiple works of `userID` inside one write transaction,
// querying `LiveUserWorkFiles` in chunks of <= 500 to eliminate per-work N+1 round-trips.
func SyncWorkStatesTx(ctx context.Context, q *db.Queries, userID string, workIDs []string, now int64) error {
	if userID == "" || len(workIDs) == 0 {
		return nil
	}
	uniq := make([]string, 0, len(workIDs))
	seen := make(map[string]bool, len(workIDs))
	for _, wid := range workIDs {
		if wid != "" && !seen[wid] {
			seen[wid] = true
			uniq = append(uniq, wid)
		}
	}
	if len(uniq) == 0 {
		return nil
	}
	slices.Sort(uniq)

	rowsByWork := make(map[string][]db.LiveUserWorkFilesRow, len(uniq))
	const batch = 500
	for start := 0; start < len(uniq); start += batch {
		chunkRows, err := q.LiveUserWorkFiles(ctx, db.LiveUserWorkFilesParams{
			UserID:  userID,
			WorkIds: uniq[start:min(start+batch, len(uniq))],
		})
		if err != nil {
			return err
		}
		for i := range chunkRows {
			wid := chunkRows[i].WorkID
			rowsByWork[wid] = append(rowsByWork[wid], chunkRows[i])
		}
	}

	var (
		stateItems   []userWorkStateBatchItem
		siblingItems []siblingStateBatchItem
		missingWorks []string
	)
	for _, wid := range uniq {
		rows := rowsByWork[wid]
		if len(rows) == 0 {
			missingWorks = append(missingWorks, wid)
			continue
		}
		state, siblings := resolveWorkStateFromRows(wid, rows, now)
		stateItems = append(stateItems, state)
		siblingItems = append(siblingItems, siblings...)
	}
	if err := batchSyncSiblingStates(ctx, q, userID, siblingItems, now); err != nil {
		return err
	}
	if err := batchUpsertUserWorkStates(ctx, q, userID, stateItems); err != nil {
		return err
	}
	return batchDeleteUserWorkStates(ctx, q, userID, missingWorks)
}

func resolveWorkStateFromRows(workID string, rows []db.LiveUserWorkFilesRow, now int64) (userWorkStateBatchItem, []siblingStateBatchItem) {
	slices.SortFunc(rows, func(a, b db.LiveUserWorkFilesRow) int {
		return cmp.Compare(a.Book.BookHash, b.Book.BookHash)
	})

	// 1. Resolve winning shelf (group) across live rows using Readest's group LWW + non-empty tie-break.
	groupWinner := &rows[0].Book
	for i := 1; i < len(rows); i++ {
		if groupBeats(&rows[i].Book, groupWinner) {
			groupWinner = &rows[i].Book
		}
	}
	normShelf := ""
	if groupWinner.GroupName != nil {
		normShelf = NormalizeShelf(*groupWinner.GroupName)
	}
	var winGroupID, winGroupName *string
	winGroupAt := groupWinner.GroupUpdatedAt
	if normShelf != "" {
		winGroupID = new(GroupID(normShelf))
		winGroupName = new(normShelf)
	}

	// 2. Resolve winning reading status across live rows.
	statusWinner := &rows[0].Book
	for i := 1; i < len(rows); i++ {
		if statusBeats(&rows[i].Book, statusWinner) {
			statusWinner = &rows[i].Book
		}
	}
	normStatus := ""
	if statusWinner.ReadingStatus != nil {
		normStatus = strings.TrimSpace(*statusWinner.ReadingStatus)
	}
	var winStatus *string
	winStatusAt := statusWinner.ReadingStatusUpdatedAt
	if normStatus != "" {
		winStatus = new(normStatus)
	}

	// 3. Resolve winning reading progress across live rows with valid [cur, total] by (readAt, book_hash).
	var (
		winProgJSON   *string
		winProgHash   *string
		winLastReadAt *int64
		hasProg       bool
		bestReadScore int64
		bestReadHash  string
	)
	for i := range rows {
		r := &rows[i]
		_, progJSON, readAt, ok := EffectiveFileReading(r.Book.Progress, r.Book.UpdatedAt, r.CfgProgress, r.CfgUpdatedAt, r.CfgDeletedAt)
		if !ok {
			continue
		}
		score := int64(math.MinInt64)
		if readAt != nil {
			score = *readAt
		}
		if !hasProg || score > bestReadScore || (score == bestReadScore && r.Book.BookHash > bestReadHash) {
			hasProg = true
			bestReadScore = score
			bestReadHash = r.Book.BookHash
			winProgJSON = new(progJSON)
			winProgHash = new(r.Book.BookHash)
			winLastReadAt = copyInt64Ptr(readAt)
		}
	}

	// 4. Collect winning shelf & reading status updates for sibling live `books` rows ONLY when changed.
	stateUpdatedAt := now
	var siblings []siblingStateBatchItem
	for i := range rows {
		b := &rows[i].Book
		if u := msPtr(b.UpdatedAt); u > stateUpdatedAt {
			stateUpdatedAt = u
		}
		sameGroup := ptrStrEq(b.GroupID, winGroupID) &&
			ptrStrEq(b.GroupName, winGroupName) &&
			ptrInt64Eq(b.GroupUpdatedAt, winGroupAt)
		sameStatus := ptrStrEq(b.ReadingStatus, winStatus) &&
			ptrInt64Eq(b.ReadingStatusUpdatedAt, winStatusAt)
		if sameGroup && sameStatus {
			continue
		}
		siblings = append(siblings, siblingStateBatchItem{
			BookHash:               b.BookHash,
			GroupID:                winGroupID,
			GroupName:              winGroupName,
			GroupUpdatedAt:         winGroupAt,
			ReadingStatus:          winStatus,
			ReadingStatusUpdatedAt: winStatusAt,
		})
	}

	if g := msPtr(winGroupAt); g > stateUpdatedAt {
		stateUpdatedAt = g
	}
	if s := msPtr(winStatusAt); s > stateUpdatedAt {
		stateUpdatedAt = s
	}
	if lr := msPtr(winLastReadAt); lr > stateUpdatedAt {
		stateUpdatedAt = lr
	}

	return userWorkStateBatchItem{
		WorkID:                 workID,
		GroupName:              normShelf,
		GroupUpdatedAt:         msPtr(winGroupAt),
		ReadingStatus:          normStatus,
		ReadingStatusUpdatedAt: msPtr(winStatusAt),
		Progress:               winProgJSON,
		ProgressBookHash:       winProgHash,
		LastReadAt:             winLastReadAt,
		UpdatedAt:              stateUpdatedAt,
	}, siblings
}

func groupBeats(cand, cur *db.Book) bool {
	cAt, sAt := msPtr(cand.GroupUpdatedAt), msPtr(cur.GroupUpdatedAt)
	if cAt != sAt {
		return cAt > sAt
	}
	candHas := cand.GroupName != nil && NormalizeShelf(*cand.GroupName) != ""
	curHas := cur.GroupName != nil && NormalizeShelf(*cur.GroupName) != ""
	if candHas != curHas {
		return candHas
	}
	if u1, u2 := msPtr(cand.UpdatedAt), msPtr(cur.UpdatedAt); u1 != u2 {
		return u1 > u2
	}
	return cand.BookHash < cur.BookHash
}

func statusBeats(cand, cur *db.Book) bool {
	cAt, sAt := msPtr(cand.ReadingStatusUpdatedAt), msPtr(cur.ReadingStatusUpdatedAt)
	if cAt != sAt {
		return cAt > sAt
	}
	candHas := cand.ReadingStatus != nil && strings.TrimSpace(*cand.ReadingStatus) != ""
	curHas := cur.ReadingStatus != nil && strings.TrimSpace(*cur.ReadingStatus) != ""
	if candHas != curHas {
		return candHas
	}
	if u1, u2 := msPtr(cand.UpdatedAt), msPtr(cur.UpdatedAt); u1 != u2 {
		return u1 > u2
	}
	return cand.BookHash < cur.BookHash
}

func ptrStrEq(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func ptrInt64Eq(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// BookRow builds the authoritative Readest `books` row for a library file materialized into a user's
// personal shelves or reading list (ADR 0014): physical fields come from lb, bibliographic/cover fields from w.
func BookRow(w *db.Work, lb *db.LibraryBook, userID string, now int64) db.Book {
	b := db.Book{
		UserID:            userID,
		BookHash:          lb.Hash,
		Format:            lb.Format,
		Title:             w.Title,
		OriginalFilename:  new(lb.OriginalFilename),
		Author:            strings.Join(decodeList(w.Authors), ", "),
		Tags:              new(w.Tags),
		PageCount:         lb.PageCount,
		Metadata:          new(readestWorkMetadata(w)),
		MetadataUpdatedAt: new(w.UpdatedAt),
		CreatedAt:         new(lb.CreatedAt),
		UpdatedAt:         new(lb.CreatedAt),
		UploadedAt:        new(lb.CreatedAt),
		SyncedAt:          now,
	}
	if w.CoverHash != "" {
		b.CoverHash, b.CoverUpdatedAt = new(w.CoverHash), new(w.UpdatedAt)
	}
	return b
}

// CleanSyncBaseRow constructs the clean base `db.Book` row used when a Readest client inserts a new row
// (`tombstoned == nil`) or resurrects a tombstoned row (`tombstoned != nil`, [R1-2]):
//   - Pre-delete `Group*` and `ReadingStatus*` on `tombstoned` are wiped so stale trash/old-shelf clocks
//     never leak back into surviving sibling formats;
//   - Only file-specific `CreatedAt`, `MetaHash`, `SourceTitle`, and `Progress` (plus `DeletedAt`/`UpdatedAt`
//     for merge comparison) are retained from `tombstoned`;
//   - Current work-level `uws` shelf & reading status (with their clocks) are injected into the base row.
func CleanSyncBaseRow(w *db.Work, lb *db.LibraryBook, tombstoned *db.Book, uws *db.UserWorkState, userID string, now int64) db.Book {
	base := BookRow(w, lb, userID, now)
	if tombstoned == nil {
		base.UpdatedAt = new(now - 1)
	} else {
		base.MetaHash = tombstoned.MetaHash
		base.SourceTitle = tombstoned.SourceTitle
		base.Progress = tombstoned.Progress
		if tombstoned.CreatedAt != nil {
			base.CreatedAt = tombstoned.CreatedAt
		}
		base.UpdatedAt = tombstoned.UpdatedAt
		base.DeletedAt = tombstoned.DeletedAt
	}
	if uws != nil {
		if s := NormalizeShelf(uws.GroupName); s != "" {
			base.GroupID = new(GroupID(s))
			base.GroupName = new(s)
			base.GroupUpdatedAt = new(uws.GroupUpdatedAt)
		} else if uws.GroupUpdatedAt > 0 {
			base.GroupUpdatedAt = new(uws.GroupUpdatedAt)
		}
		if st := strings.TrimSpace(uws.ReadingStatus); st != "" {
			base.ReadingStatus = new(st)
			base.ReadingStatusUpdatedAt = new(uws.ReadingStatusUpdatedAt)
		} else if uws.ReadingStatusUpdatedAt > 0 {
			base.ReadingStatusUpdatedAt = new(uws.ReadingStatusUpdatedAt)
		}
	}
	return base
}

// readestWorkMetadata renders a work's bibliographic fields as Readest's BookMetadata JSON.
func readestWorkMetadata(w *db.Work) string {
	m := map[string]any{
		"title":    w.Title,
		"author":   strings.Join(decodeList(w.Authors), ", "),
		"language": w.Language,
	}
	put := func(k, v string) {
		if v != "" {
			m[k] = v
		}
	}
	put("publisher", w.Publisher)
	put("published", w.Published)
	put("description", w.Description)
	put("isbn", w.Isbn)
	put("identifier", w.Isbn)
	put("series", w.Series)
	if w.SeriesIndex != nil && w.Series != "" {
		m["seriesIndex"] = *w.SeriesIndex
	}
	if tags := decodeList(w.Tags); len(tags) > 0 {
		m["subject"] = tags
	}
	return marshalJSON(m)
}

type stateMutation struct {
	shelfSet     bool
	wantShelf    string // normalized
	statusSet    bool
	wantStatus   string // trimmed
	skipIfLive   bool   // no-op when target row is already live
	convergeWork bool   // run SyncWorkStateTx after mutating
}

// materializeUserWorkBookTx is the single internal transaction primitive for ensuring `(userID, targetLB.Hash)`
// is a live Readest `books` row (inserting missing rows, cleanly reviving tombstones with monotonic clear clocks
// and config-reconciled progress, or updating live rows) and optionally converging `SyncWorkStateTx`.
func materializeUserWorkBookTx(
	ctx context.Context,
	q *db.Queries,
	w *db.Work,
	targetLB *db.LibraryBook,
	liveRows []db.LiveUserWorkFilesRow,
	uwsPtr *db.UserWorkState,
	userID string,
	mut stateMutation,
	now int64,
) error {
	if targetLB == nil || !ReadestCanOpen(targetLB.Format) || userID == "" {
		return nil
	}
	gClock := maxGroupClock(now, liveRows)
	sClock := maxStatusClock(now, liveRows)

	existing, err := q.GetBook(ctx, db.GetBookParams{UserID: userID, BookHash: targetLB.Hash})
	switch {
	case store.IsNotFound(err):
		row := CleanSyncBaseRow(w, targetLB, nil, uwsPtr, userID, now)
		row.UpdatedAt = &now
		row.SyncedAt = now
		applyExplicitStateToRow(&row, mut.shelfSet, mut.wantShelf, gClock, mut.statusSet, mut.wantStatus, sClock)
		if err := q.UpsertBook(ctx, ToUpsertBookParams(&row)); err != nil {
			return err
		}
	case err != nil:
		return err
	case existing.DeletedAt != nil:
		reviveAt := max(now, msPtr(existing.UpdatedAt)+1, msPtr(existing.DeletedAt)+1)
		gClock = max(gClock, reviveAt, msPtr(existing.GroupUpdatedAt)+1)
		sClock = max(sClock, reviveAt, msPtr(existing.ReadingStatusUpdatedAt)+1)
		syncAt := max(now, existing.SyncedAt+1)

		var cfgPtr *db.BookConfig
		if cfg, cerr := q.GetConfig(ctx, db.GetConfigParams{UserID: userID, BookHash: targetLB.Hash}); cerr == nil {
			cfgPtr = &cfg
		} else if !store.IsNotFound(cerr) {
			return cerr
		}

		row := CleanSyncBaseRow(w, targetLB, &existing, uwsPtr, userID, syncAt)
		ReconcileRevivedTombstoneProgress(&row, &existing, cfgPtr)
		row.UpdatedAt = &reviveAt
		row.DeletedAt = nil
		row.SyncedAt = syncAt
		if uwsPtr == nil {
			if existing.GroupUpdatedAt != nil || existing.GroupName != nil {
				row.GroupUpdatedAt = &gClock
			}
			if existing.ReadingStatusUpdatedAt != nil || existing.ReadingStatus != nil {
				row.ReadingStatusUpdatedAt = &sClock
			}
		} else {
			if row.GroupUpdatedAt != nil && *row.GroupUpdatedAt < gClock {
				row.GroupUpdatedAt = &gClock
			}
			if row.ReadingStatusUpdatedAt != nil && *row.ReadingStatusUpdatedAt < sClock {
				row.ReadingStatusUpdatedAt = &sClock
			}
		}
		applyExplicitStateToRow(&row, mut.shelfSet, mut.wantShelf, gClock, mut.statusSet, mut.wantStatus, sClock)
		if err := q.UpsertBook(ctx, ToUpsertBookParams(&row)); err != nil {
			return err
		}
	default:
		if mut.skipIfLive {
			return nil
		}
		if mut.shelfSet {
			var gid, gname *string
			if mut.wantShelf != "" {
				gid, gname = new(GroupID(mut.wantShelf)), new(mut.wantShelf)
			}
			if _, err := q.SetBookGroup(ctx, db.SetBookGroupParams{
				GroupID: gid, GroupName: gname, Clock: &gClock, SyncedAt: now,
				UserID: userID, BookHash: targetLB.Hash,
			}); err != nil {
				return err
			}
		}
		if mut.statusSet {
			var stPtr *string
			if mut.wantStatus != "" {
				stPtr = &mut.wantStatus
			}
			if _, err := q.SetBookReadingStatus(ctx, db.SetBookReadingStatusParams{
				ReadingStatus: stPtr, Clock: &sClock, SyncedAt: now,
				UserID: userID, BookHash: targetLB.Hash,
			}); err != nil {
				return err
			}
		}
	}

	// If shelfSet or statusSet explicitly cleared one field while activating the other, propagate the clear
	// clock to existing live sibling rows before SyncWorkStateTx converges.
	if (mut.shelfSet && mut.wantShelf == "") || (mut.statusSet && mut.wantStatus == "") {
		if mut.shelfSet && mut.wantShelf == "" {
			items := make([]bookGroupBatchItem, 0, len(liveRows))
			for i := range liveRows {
				b := &liveRows[i].Book
				if b.BookHash == targetLB.Hash {
					continue
				}
				items = append(items, bookGroupBatchItem{BookHash: b.BookHash, Clock: gClock})
			}
			if err := batchSetBookGroup(ctx, q, userID, items, now); err != nil {
				return err
			}
		}
		if mut.statusSet && mut.wantStatus == "" {
			items := make([]bookStatusBatchItem, 0, len(liveRows))
			for i := range liveRows {
				b := &liveRows[i].Book
				if b.BookHash == targetLB.Hash {
					continue
				}
				items = append(items, bookStatusBatchItem{BookHash: b.BookHash, Clock: sClock})
			}
			if err := batchSetBookReadingStatus(ctx, q, userID, items, now); err != nil {
				return err
			}
		}
	}

	if mut.convergeWork {
		return SyncWorkStateTx(ctx, q, userID, w.ID, now)
	}
	return nil
}

// materializeSurvivingShelfBookTx ensures userID has a live Readest `books` row on surviveLB inheriting uws's
// shelf and reading status (without copying another file's reading progress). Used when deleting or moving
// away the only file a user had materialized in a multi-file work ([R1-7], Red-Team #7).
func materializeSurvivingShelfBookTx(ctx context.Context, q *db.Queries, w *db.Work, surviveLB *db.LibraryBook, uws *db.UserWorkState, now int64) error {
	if surviveLB == nil || !ReadestCanOpen(surviveLB.Format) || uws == nil {
		return nil
	}
	return materializeUserWorkBookTx(ctx, q, w, surviveLB, nil, uws, uws.UserID, stateMutation{
		skipIfLive:   true,
		convergeWork: false,
	}, now)
}

// preserveOrphanedWorkShelvesTx checks every user with state on work w before leavingHash is deleted or
// moved out of w. If w still has a Readest-openable surviving file and a user's only live row on w was
// leavingHash, that user's shelf and reading status are materialized onto the surviving representative file.
func preserveOrphanedWorkShelvesTx(ctx context.Context, q *db.Queries, w *db.Work, survivingFiles []db.LibraryBook, leavingHash string, now int64) error {
	surviveLB := PickBestReadestFile(survivingFiles, w.PinnedHash)
	if surviveLB == nil {
		return nil
	}
	uids, err := q.UsersWithWorkState(ctx, w.ID)
	if err != nil {
		return err
	}
	for _, uid := range uids {
		uws, err := q.GetUserWorkState(ctx, db.GetUserWorkStateParams{UserID: uid, WorkID: w.ID})
		if err != nil {
			if store.IsNotFound(err) {
				continue
			}
			return err
		}
		if NormalizeShelf(uws.GroupName) == "" && strings.TrimSpace(uws.ReadingStatus) == "" {
			continue
		}
		liveRows, err := q.LiveUserWorkFiles(ctx, db.LiveUserWorkFilesParams{UserID: uid, WorkIds: []string{w.ID}})
		if err != nil {
			return err
		}
		hasOtherLive := false
		for i := range liveRows {
			if liveRows[i].Book.BookHash != leavingHash {
				hasOtherLive = true
				break
			}
		}
		if !hasOtherLive {
			if err := materializeSurvivingShelfBookTx(ctx, q, w, surviveLB, &uws, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func collectUsersByWorkTx(ctx context.Context, q *db.Queries, workIDs []string) (map[string][]string, error) {
	uniq := make([]string, 0, len(workIDs))
	seenW := make(map[string]bool, len(workIDs))
	for _, wid := range workIDs {
		if wid != "" && !seenW[wid] {
			seenW[wid] = true
			uniq = append(uniq, wid)
		}
	}
	out := make(map[string][]string, len(uniq))
	if len(uniq) == 0 {
		return out, nil
	}
	seenPair := make(map[string]map[string]bool, len(uniq))
	add := func(wid, uid string) {
		if wid == "" || uid == "" {
			return
		}
		m := seenPair[wid]
		if m == nil {
			m = make(map[string]bool)
			seenPair[wid] = m
		}
		if !m[uid] {
			m[uid] = true
			out[wid] = append(out[wid], uid)
		}
	}

	const batch = 500
	for start := 0; start < len(uniq); start += batch {
		chunk := uniq[start:min(start+batch, len(uniq))]
		r1, err := q.WorkUsersWithState(ctx, chunk)
		if err != nil {
			return nil, err
		}
		for i := range r1 {
			add(r1[i].WorkID, r1[i].UserID)
		}
		r2, err := q.WorkUsersWithLiveBooks(ctx, chunk)
		if err != nil {
			return nil, err
		}
		for i := range r2 {
			add(r2[i].WorkID, r2[i].UserID)
		}
	}
	for wid := range out {
		slices.Sort(out[wid])
	}
	return out, nil
}

func collectWorkAffectedUsersTx(ctx context.Context, q *db.Queries, workIDs ...string) ([]string, error) {
	byWork, err := collectUsersByWorkTx(ctx, q, workIDs)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var out []string
	for _, us := range byWork {
		for _, u := range us {
			if !seen[u] {
				seen[u] = true
				out = append(out, u)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}
