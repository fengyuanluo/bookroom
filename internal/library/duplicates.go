package library

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"bookroom/internal/apperr"
	"bookroom/internal/blobstore"
	"bookroom/internal/model"
	"bookroom/internal/store"
	"bookroom/internal/store/db"
)

type duplicateCursor struct {
	Rank      int    `json:"r"`
	MinWorkID string `json:"w"`
}

func (c duplicateCursor) encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeDuplicateCursor(s string) (duplicateCursor, bool, error) {
	var c duplicateCursor
	if s == "" {
		return c, false, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, false, apperr.BadRequest("invalid cursor")
	}
	if (c.Rank != 0 && c.Rank != 1) || !IsWorkID(c.MinWorkID) {
		return c, false, apperr.BadRequest("invalid cursor")
	}
	return c, true, nil
}

type dupScanNode struct {
	id           string
	title        string
	normTitle    string
	normAuthor   string
	series       string
	seriesIndex  *float64
	isbn         string
	workType     string
	hasCover     bool
	lockCount    int
	metaRichness int
	bestFmtRank  int
	createdAt    int64
	volBucket    string
	cleanEdTitle string
	repFilename  string
}

type workFileScan struct {
	bestFmtRank      int
	hasFmt           bool
	explicitVol      string
	explicitConflict bool
	numStem          string
	numVal           int
	hasNum           bool
	numConflict      bool
	repFilename      string
}

type dupEdgeKind int

const (
	dupEdgeNone dupEdgeKind = iota
	dupEdgeAuthorless
	dupEdgeEditionTitle
	dupEdgeTitleAuthor
	dupEdgeISBN
)

func (k dupEdgeKind) confidenceAndReason() (int, model.DuplicateWorkGroupConfidence, model.DuplicateWorkGroupReason) {
	switch k {
	case dupEdgeISBN:
		return 0, model.ConfidenceHigh, model.DuplicateReasonIsbn
	case dupEdgeTitleAuthor:
		return 0, model.ConfidenceHigh, model.DuplicateReasonTitleAuthor
	default:
		return 1, model.ConfidenceMedium, model.DuplicateReasonEditionTitle
	}
}

type dupCluster struct {
	rank            int
	confidence      model.DuplicateWorkGroupConfidence
	reason          model.DuplicateWorkGroupReason
	key             string
	minWorkID       string
	suggestedTarget string
	memberIdxs      []int
}

type unionFind struct {
	parent []int
	edge   []dupEdgeKind
	key    []string
}

func newUnionFind(n int) *unionFind {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	return &unionFind{
		parent: p,
		edge:   make([]dupEdgeKind, n),
		key:    make([]string, n),
	}
}

func (u *unionFind) find(x int) int {
	for u.parent[x] != x {
		u.parent[x] = u.parent[u.parent[x]]
		x = u.parent[x]
	}
	return x
}

func (u *unionFind) union(a, b int, kind dupEdgeKind, bucketKey string) {
	ra, rb := u.find(a), u.find(b)
	if ra != rb {
		if ra > rb {
			ra, rb = rb, ra
		}
		u.parent[rb] = ra
		if u.edge[rb] > u.edge[ra] || (u.edge[rb] == u.edge[ra] && u.key[rb] < u.key[ra] && u.key[rb] != "") {
			u.edge[ra] = u.edge[rb]
			u.key[ra] = u.key[rb]
		}
	}
	if kind > u.edge[ra] || (kind == u.edge[ra] && (u.key[ra] == "" || bucketKey < u.key[ra])) {
		u.edge[ra] = kind
		u.key[ra] = bucketKey
	}
}

// scanDuplicateClusters loads nodes and their computed clusters through the
// version-invalidated cache, coalescing concurrent scans (F-34). Clusters are
// cached alongside nodes so paging does not rebuild buckets + union-find per page.
func (s *Service) scanDuplicateClusters(ctx context.Context) ([]dupScanNode, []dupCluster, error) {
	version, ok := s.cacheVersion(ctx)
	if !ok {
		nodes, err := s.loadDuplicateNodes(ctx)
		if err != nil {
			return nil, nil, err
		}
		return nodes, computeDupClusters(nodes), nil
	}
	now := time.Now()
	s.cache.mu.Lock()
	if entry := s.cache.dupNodes; entry != nil && entry.version == version && now.Before(entry.expires) {
		nodes, clusters := entry.nodes, entry.clusters
		s.cache.mu.Unlock()
		return nodes, clusters, nil
	}
	s.cache.mu.Unlock()

	type result struct {
		nodes    []dupScanNode
		clusters []dupCluster
	}
	val, err := s.doFlight(ctx, "dup:"+itoa(version), func(loadCtx context.Context) (any, error) {
		nodes, err := s.loadDuplicateNodes(loadCtx)
		if err != nil {
			return nil, err
		}
		clusters := computeDupClusters(nodes)
		if len(nodes) <= maxDupCacheNodes {
			s.cache.mu.Lock()
			s.cache.dupNodes = &dupNodesCacheEntry{version: version, expires: time.Now().Add(cacheTTL), nodes: nodes, clusters: clusters}
			s.cache.mu.Unlock()
		}
		return result{nodes, clusters}, nil
	})
	if err != nil {
		return nil, nil, err
	}
	res := val.(result)
	return res.nodes, res.clusters, nil
}

func (s *Service) loadDuplicateNodes(ctx context.Context) ([]dupScanNode, error) {
	// F-34: both scans run in one WAL read snapshot so nodes never mix two commits.
	tx, err := s.st.R.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// 1. Single sequential pass over `library_books` collecting best format rank AND unique non-conflicting
	//    filename volume markers per work so multi-volume sets (e.g. `OnePiece_v01..v100.cbz` with identical
	//    `<Title>One Piece</Title>` and missing numeric `series_index`) partition into O(1) per-volume buckets.
	fileScanByWork := make(map[string]*workFileScan, 1024)
	fmtRows, err := tx.QueryContext(ctx, `SELECT format, work_id, original_filename FROM library_books WHERE superseded_at IS NULL`)
	if err != nil {
		return nil, err
	}
	for fmtRows.Next() {
		var f, wid, origName string
		if err := fmtRows.Scan(&f, &wid, &origName); err != nil {
			_ = fmtRows.Close()
			return nil, err
		}
		wf := fileScanByWork[wid]
		if wf == nil {
			wf = &workFileScan{}
			fileScanByWork[wid] = wf
		}
		r := FormatPriority(Format(f))
		if !wf.hasFmt || r < wf.bestFmtRank {
			wf.bestFmtRank = r
			wf.hasFmt = true
		}
		if wf.repFilename == "" && origName != "" {
			wf.repFilename = origName
		}
		stem := filenameStem(origName)
		if vf := ExtractExplicitVolumeMarker(stem); vf != "" {
			if wf.explicitVol == "" {
				wf.explicitVol = vf
			} else if wf.explicitVol != vf {
				wf.explicitConflict = true
			}
		} else if nStem, nVal, ok := splitStemTrailingNumber(stem); ok && nStem != "" {
			if !wf.hasNum {
				wf.hasNum = true
				wf.numStem = nStem
				wf.numVal = nVal
			} else if wf.numStem != nStem || wf.numVal != nVal {
				wf.numConflict = true
			}
		}
	}
	if err := fmtRows.Err(); err != nil {
		_ = fmtRows.Close()
		return nil, err
	}
	_ = fmtRows.Close()

	// 2. Single sequential scan of lightweight `works` columns.
	// Richness fields are projected as booleans in SQL; full description/authors/tags
	// text is never materialized just to test emptiness (F-34).
	wRows, err := tx.QueryContext(ctx, `SELECT id, title, norm_title, norm_author, series, series_index,
		isbn, work_type, (cover_file != ''), locked_fields,
		(authors != '' AND authors != '[]'), (description != ''), (publisher != ''),
		(published != ''), (language != ''), (tags != '' AND tags != '[]'), created_at
		FROM works ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	nodes := make([]dupScanNode, 0, len(fileScanByWork))
	for wRows.Next() {
		var (
			n                        dupScanNode
			lockedFields             string
			hasCover, hasAuthors     int
			hasDesc, hasPub, hasPubd int
			hasLang, hasTags         int
		)
		if err := wRows.Scan(
			&n.id, &n.title, &n.normTitle, &n.normAuthor, &n.series, &n.seriesIndex,
			&n.isbn, &n.workType, &hasCover, &lockedFields, &hasAuthors, &hasDesc,
			&hasPub, &hasPubd, &hasLang, &hasTags, &n.createdAt,
		); err != nil {
			_ = wRows.Close()
			return nil, err
		}
		n.hasCover = hasCover != 0
		if lockedFields != "" && lockedFields != "[]" {
			n.lockCount = len(decodeFields(lockedFields))
		}
		rich := 0
		if hasAuthors != 0 {
			rich++
		}
		if n.isbn != "" {
			rich++
		}
		if hasDesc != 0 {
			rich++
		}
		if hasPub != 0 {
			rich++
		}
		if hasPubd != 0 {
			rich++
		}
		if hasLang != 0 {
			rich++
		}
		if n.series != "" {
			rich++
		}
		if hasTags != 0 {
			rich++
		}
		n.metaRichness = rich
		wf := fileScanByWork[n.id]
		if wf != nil && wf.hasFmt {
			n.bestFmtRank = wf.bestFmtRank
		} else {
			n.bestFmtRank = 100
		}
		n.volBucket = ExtractVolumeBucketKey(n.title, n.normTitle, n.seriesIndex)
		if wf != nil {
			if !wf.explicitConflict && !wf.numConflict {
				n.repFilename = wf.repFilename
			}
			if n.volBucket == "" {
				if !wf.explicitConflict && wf.explicitVol != "" {
					n.volBucket = wf.explicitVol
				} else if !wf.numConflict && wf.hasNum && n.normTitle != "" && wf.numStem == n.normTitle {
					n.volBucket = "t:" + strconv.Itoa(wf.numVal)
				}
			}
		}
		if n.normAuthor != "" {
			if mightContainEditionKeyword(n.title) {
				n.cleanEdTitle = CleanEditionTitle(n.title)
			} else {
				n.cleanEdTitle = n.normTitle
			}
		}
		nodes = append(nodes, n)
	}
	if err := wRows.Err(); err != nil {
		_ = wRows.Close()
		return nil, err
	}
	_ = wRows.Close()
	return nodes, nil
}

// computeDupClusters builds volume-disambiguated hash buckets + union-find (F-34:
// result is cached with the nodes, so this O(N) pass runs once per data version).
func computeDupClusters(nodes []dupScanNode) []dupCluster {
	// 3. Populate O(N) volume-disambiguated hash bucket maps, including an authorless
	//    (title + series + volume) bucket so authorless duplicates appear in preview without unsafe auto-ingest merging.
	isbnBuckets := make(map[string][]int)
	taBuckets := make(map[string][]int, len(nodes))
	edBuckets := make(map[string][]int, len(nodes))
	tsBuckets := make(map[string][]int)
	edBucketHasEditionDiff := make(map[string]bool)

	for i := range nodes {
		nd := &nodes[i]
		if nd.isbn != "" && nd.workType != string(model.WorkTypeWebnovel) {
			k := "isbn:" + nd.isbn + "|" + nd.volBucket
			isbnBuckets[k] = append(isbnBuckets[k], i)
		}
		if nd.normTitle != "" && nd.normAuthor != "" {
			k := "ta:" + nd.normTitle + "\x00" + nd.normAuthor + "|" + nd.volBucket
			taBuckets[k] = append(taBuckets[k], i)
		}
		if nd.cleanEdTitle != "" && nd.normAuthor != "" {
			k := "ed:" + nd.cleanEdTitle + "\x00" + nd.normAuthor + "|" + nd.volBucket
			edBuckets[k] = append(edBuckets[k], i)
			if nd.cleanEdTitle != nd.normTitle {
				edBucketHasEditionDiff[k] = true
			}
		}
		if nd.normAuthor == "" && nd.normTitle != "" {
			edTitle := nd.normTitle
			if mightContainEditionKeyword(nd.title) {
				if ce := CleanEditionTitle(nd.title); ce != "" {
					edTitle = ce
				}
			}
			normSeries := store.FoldAlnumNFKC(nd.series)
			k := "ts:" + edTitle + "\x00" + normSeries + "|" + nd.volBucket
			tsBuckets[k] = append(tsBuckets[k], i)
		}
	}
	for k := range edBuckets {
		if !edBucketHasEditionDiff[k] {
			delete(edBuckets, k)
		}
	}

	uf := newUnionFind(len(nodes))

	linkBucket := func(bucketMap map[string][]int, baseKind dupEdgeKind) {
		for k, idxs := range bucketMap {
			if len(idxs) < 2 {
				continue
			}
			// Within a single per-volume bucket, anchor compatible nodes in O(|bucket|) against representative anchors
			// (different workType/series_index partitions stay disjoint without quadratic blowup).
			var reps []int
			for _, idx := range idxs {
				matchedRep := -1
				for _, r := range reps {
					if !dupNodesCompatible(&nodes[r], &nodes[idx]) {
						continue
					}
					if baseKind == dupEdgeAuthorless && nodes[r].isbn != "" && nodes[idx].isbn != "" && nodes[r].isbn != nodes[idx].isbn {
						continue
					}
					matchedRep = r
					break
				}
				if matchedRep == -1 {
					reps = append(reps, idx)
					continue
				}
				kind := baseKind
				if kind == dupEdgeTitleAuthor && nodes[matchedRep].isbn != "" && nodes[idx].isbn != "" && nodes[matchedRep].isbn != nodes[idx].isbn {
					// Same title + author with two different non-empty ISBNs (e.g. 2nd vs 3rd edition) is medium confidence.
					kind = dupEdgeEditionTitle
				}
				uf.union(matchedRep, idx, kind, strings.ReplaceAll(k, "\x00", ":"))
			}
		}
	}

	linkBucket(isbnBuckets, dupEdgeISBN)
	linkBucket(taBuckets, dupEdgeTitleAuthor)
	linkBucket(edBuckets, dupEdgeEditionTitle)
	linkBucket(tsBuckets, dupEdgeAuthorless)

	// 4. Collect connected components of size >= 2.
	compMap := map[int][]int{}
	for i := range nodes {
		r := uf.find(i)
		compMap[r] = append(compMap[r], i)
	}

	var clusters []dupCluster
	for root, members := range compMap {
		if len(members) < 2 {
			continue
		}
		// Sort members so SuggestedTargetWorkId comes first, breaking ties deterministically.
		slices.SortFunc(members, func(a, b int) int {
			return compareTargetPreference(&nodes[a], &nodes[b])
		})
		minID := nodes[members[0]].id
		for _, m := range members[1:] {
			if nodes[m].id < minID {
				minID = nodes[m].id
			}
		}
		rank, conf, reason := uf.edge[root].confidenceAndReason()
		key := uf.key[root]
		if key == "" {
			key = string(reason) + ":" + minID
		}
		clusters = append(clusters, dupCluster{
			rank:            rank,
			confidence:      conf,
			reason:          reason,
			key:             key,
			minWorkID:       minID,
			suggestedTarget: nodes[members[0]].id,
			memberIdxs:      members,
		})
	}

	// Deterministic cluster ordering & keyset cursor: `(confidenceRank ASC, minWorkId ASC)` ([R2-2]).
	slices.SortFunc(clusters, func(a, b dupCluster) int {
		if c := cmp.Compare(a.rank, b.rank); c != 0 {
			return c
		}
		return cmp.Compare(a.minWorkID, b.minWorkID)
	})
	return clusters
}

// ScanDuplicates previews candidate duplicate work clusters across the library in pure O(N) time using
// volume-disambiguated hash buckets (`isbn:<isbn13>|<vol>`, `ta:<norm_title>\x00<norm_author>|<vol>`,
// `ed:<clean_title>\x00<norm_author>|<vol>`) + Union-Find, keyset-paged by `(confidenceRank ASC, minWorkId ASC)`
// ([R1-10], [R2-2]). No O(N^2) pairwise string similarity is ever computed.
func (s *Service) ScanDuplicates(ctx context.Context, userID string, limit int, cursorStr string) (model.DuplicateWorkGroupPage, error) {
	cur, hasCursor, err := decodeDuplicateCursor(cursorStr)
	if err != nil {
		return model.DuplicateWorkGroupPage{}, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	// 1+2. Load nodes + clusters through the short-lived version-invalidated cache.
	nodes, clusters, err := s.scanDuplicateClusters(ctx)
	if err != nil {
		return model.DuplicateWorkGroupPage{}, err
	}

	if len(nodes) < 2 {
		return model.DuplicateWorkGroupPage{Items: []model.DuplicateGroup{}, Total: 0}, nil
	}

	total := len(clusters)
	startIdx := 0
	if hasCursor {
		startIdx = len(clusters)
		for i := range clusters {
			if clusters[i].rank > cur.Rank || (clusters[i].rank == cur.Rank && clusters[i].minWorkID > cur.MinWorkID) {
				startIdx = i
				break
			}
		}
	}

	endIdx := min(startIdx+limit, len(clusters))
	pageSlice := clusters[startIdx:endIdx]

	// 5. Hydrate full `model.Book` + `files[]` ONLY for works on the current page.
	var needWorkIDs []string
	for i := range pageSlice {
		for _, m := range pageSlice[i].memberIdxs {
			needWorkIDs = append(needWorkIDs, nodes[m].id)
		}
	}
	hydratedBooks, err := s.getWorksOrdered(ctx, userID, needWorkIDs, false)
	if err != nil {
		return model.DuplicateWorkGroupPage{}, err
	}
	hydratedByID := make(map[string]model.Book, len(hydratedBooks))
	for i := range hydratedBooks {
		if hydratedBooks[i].WorkId != nil {
			hydratedByID[*hydratedBooks[i].WorkId] = hydratedBooks[i]
		}
	}

	items := make([]model.DuplicateGroup, 0, len(pageSlice))
	for i := range pageSlice {
		cl := &pageSlice[i]
		worksOut := make([]model.Book, 0, len(cl.memberIdxs))
		for _, m := range cl.memberIdxs {
			if b, ok := hydratedByID[nodes[m].id]; ok {
				worksOut = append(worksOut, b)
			}
		}
		items = append(items, model.DuplicateGroup{
			Key:                   cl.key,
			Confidence:            cl.confidence,
			Reason:                cl.reason,
			SuggestedTargetWorkId: cl.suggestedTarget,
			Works:                 worksOut,
		})
	}

	out := model.DuplicateWorkGroupPage{
		Items: items,
		Total: total,
	}
	if endIdx < len(clusters) && len(pageSlice) > 0 {
		last := pageSlice[len(pageSlice)-1]
		out.NextCursor = new((duplicateCursor{Rank: last.rank, MinWorkID: last.minWorkID}).encode())
	}
	return out, nil
}

// getWorksOrdered batch-loads and hydrates `workIDs` in caller order without per-work N+1 queries.
func (s *Service) getWorksOrdered(ctx context.Context, userID string, workIDs []string, alwaysQueryLiveFiles bool) ([]model.Book, error) {
	if len(workIDs) == 0 {
		return []model.Book{}, nil
	}
	workByID := make(map[string]db.Work, len(workIDs))
	const batch = 500
	for start := 0; start < len(workIDs); start += batch {
		ws, err := s.st.Q.GetWorksByIDs(ctx, workIDs[start:min(start+batch, len(workIDs))])
		if err != nil {
			return nil, err
		}
		for i := range ws {
			workByID[ws[i].ID] = ws[i]
		}
	}
	stateByID := make(map[string]workUserRow, len(workIDs))
	if userID != "" {
		for start := 0; start < len(workIDs); start += batch {
			uwsList, err := s.st.Q.GetUserWorkStatesByWorks(ctx, db.GetUserWorkStatesByWorksParams{
				UserID:  userID,
				WorkIds: workIDs[start:min(start+batch, len(workIDs))],
			})
			if err != nil {
				return nil, err
			}
			for i := range uwsList {
				u := uwsList[i]
				stateByID[u.WorkID] = workUserRow{
					stateWorkID:   &u.WorkID,
					groupName:     &u.GroupName,
					readingStatus: &u.ReadingStatus,
					progress:      u.Progress,
					progressHash:  u.ProgressBookHash,
					lastReadAt:    u.LastReadAt,
				}
			}
		}
	}
	orderedWorks := make([]db.Work, 0, len(workIDs))
	orderedStates := make([]workUserRow, 0, len(workIDs))
	for _, wid := range workIDs {
		if w, ok := workByID[wid]; ok {
			orderedWorks = append(orderedWorks, w)
			orderedStates = append(orderedStates, stateByID[wid])
		}
	}
	return s.hydrateWorks(ctx, userID, orderedWorks, orderedStates, "", "", alwaysQueryLiveFiles)
}

func dupNodesCompatible(a, b *dupScanNode) bool {
	if !workTypesCompatible(a.workType, a.isbn, b.workType, b.isbn) {
		return false
	}
	if a.seriesIndex != nil && b.seriesIndex != nil && *a.seriesIndex != *b.seriesIndex {
		return false
	}
	var bFiles []db.LibraryBook
	if b.repFilename != "" {
		bFiles = []db.LibraryBook{{OriginalFilename: b.repFilename}}
	}
	if !volumesCompatible(a.title, a.repFilename, b.title, bFiles) {
		return false
	}
	return true
}

// compareTargetPreference orders candidate works within a duplicate cluster so the best target comes first:
// locked fields > has cover > metadata completeness > best format priority > earliest createdAt > workId ASC.
func compareTargetPreference(a, b *dupScanNode) int {
	aHasLock, bHasLock := a.lockCount > 0, b.lockCount > 0
	if aHasLock != bHasLock {
		if aHasLock {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(b.lockCount, a.lockCount); c != 0 {
		return c
	}
	if a.hasCover != b.hasCover {
		if a.hasCover {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(b.metaRichness, a.metaRichness); c != 0 {
		return c
	}
	if c := cmp.Compare(a.bestFmtRank, b.bestFmtRank); c != 0 {
		return c
	}
	if c := cmp.Compare(a.createdAt, b.createdAt); c != 0 {
		return c
	}
	return cmp.Compare(a.id, b.id)
}

// MergeWorks atomically merges one or more `(targetWorkId, sourceWorkIds[])` groups inside a single
// `BEGIN IMMEDIATE` transaction ([R2-3]):
//   - Self-merge, >200 sourceWorkIds per item, >500 total sourceWorkIds, or overlapping workIds return 400;
//   - Missing target or source workIds return 404 Not Found;
//   - Target `locked_fields` (including locked-empty cover, fields, and tags) are strictly respected;
//   - `pinned_hash` retains ONLY `targetWorkId`'s existing pin (never inheriting source pins);
//   - Superseded source cover files on disk are deleted strictly AFTER Tx commit while holding work locks.
func (s *Service) MergeWorks(ctx context.Context, userID string, merges []model.MergeWorksItem) (model.MergeWorksResponse, error) {
	if len(merges) == 0 || len(merges) > 200 {
		return model.MergeWorksResponse{}, apperr.BadRequest("merges must contain between 1 and 200 items")
	}

	seenWorkIDs := make(map[string]bool, len(merges)*2)
	allWorkIDs := make([]string, 0, len(merges)*2)
	targetOrder := make([]string, len(merges))
	totalMerged := 0

	for i := range merges {
		tID := strings.TrimSpace(merges[i].TargetWorkId)
		if !IsWorkID(tID) {
			return model.MergeWorksResponse{}, apperr.BadRequest("invalid targetWorkId")
		}
		if len(merges[i].SourceWorkIds) == 0 || len(merges[i].SourceWorkIds) > 200 {
			return model.MergeWorksResponse{}, apperr.BadRequest("sourceWorkIds must contain between 1 and 200 items")
		}
		if seenWorkIDs[tID] {
			return model.MergeWorksResponse{}, apperr.BadRequest("duplicate or overlapping workId in merge request")
		}
		seenWorkIDs[tID] = true
		allWorkIDs = append(allWorkIDs, tID)
		targetOrder[i] = tID

		for _, rawSrc := range merges[i].SourceWorkIds {
			sID := strings.TrimSpace(rawSrc)
			if !IsWorkID(sID) {
				return model.MergeWorksResponse{}, apperr.BadRequest("invalid sourceWorkId")
			}
			if sID == tID {
				return model.MergeWorksResponse{}, apperr.BadRequest("cannot merge a work into itself")
			}
			if seenWorkIDs[sID] {
				return model.MergeWorksResponse{}, apperr.BadRequest("duplicate or overlapping workId in merge request")
			}
			seenWorkIDs[sID] = true
			allWorkIDs = append(allWorkIDs, sID)
			totalMerged++
			if totalMerged > 500 {
				return model.MergeWorksResponse{}, apperr.BadRequest("cannot merge more than 500 source works in one request")
			}
		}
	}

	type coverCleanupItem struct {
		key  string
		hash string
	}
	unlock := s.lockMany(allWorkIDs...)
	var coversToDelete []coverCleanupItem
	var queuedScrape bool

	err := s.st.Tx(ctx, func(q *db.Queries) error {
		workMap := make(map[string]db.Work, len(allWorkIDs))
		const batch = 500
		for start := 0; start < len(allWorkIDs); start += batch {
			ws, err := q.GetWorksByIDs(ctx, allWorkIDs[start:min(start+batch, len(allWorkIDs))])
			if err != nil {
				return err
			}
			for i := range ws {
				workMap[ws[i].ID] = ws[i]
			}
		}
		for _, wid := range allWorkIDs {
			if _, ok := workMap[wid]; !ok {
				return apperr.NotFound("no such work: " + wid)
			}
		}

		usersByWork, err := collectUsersByWorkTx(ctx, q, allWorkIDs)
		if err != nil {
			return err
		}
		syncTargetsByUser := make(map[string][]string)

		now := time.Now().UnixMilli()
		targetWorks := make(map[string]db.Work, len(merges))
		targetPins := make(map[string]*string, len(merges))
		sourceIDsAll := make([]string, 0, totalMerged)
		for _, item := range merges {
			tID := strings.TrimSpace(item.TargetWorkId)
			target := workMap[tID]
			targetPins[tID] = target.PinnedHash

			for _, u := range usersByWork[tID] {
				syncTargetsByUser[u] = append(syncTargetsByUser[u], tID)
			}

			srcIDs := make([]string, 0, len(item.SourceWorkIds))
			for _, rawSrc := range item.SourceWorkIds {
				sID := strings.TrimSpace(rawSrc)
				for _, u := range usersByWork[sID] {
					syncTargetsByUser[u] = append(syncTargetsByUser[u], tID)
				}
				src := workMap[sID]
				adoptedCover := mergeWorkFieldsFromSource(&target, &src)
				if src.CoverFile != "" && !adoptedCover && src.CoverFile != target.CoverFile {
					coversToDelete = append(coversToDelete, coverCleanupItem{
						key:  blobstore.CoverKey(src.CoverFile),
						hash: src.CoverHash,
					})
				}
				srcIDs = append(srcIDs, sID)
				sourceIDsAll = append(sourceIDsAll, sID)
			}
			if err := q.MoveLibraryBooksWorkIDs(ctx, db.MoveLibraryBooksWorkIDsParams{
				WorkID:    tID,
				UpdatedAt: now,
				WorkIds:   srcIDs,
			}); err != nil {
				return err
			}
			targetWorks[tID] = target
		}
		if len(sourceIDsAll) > 0 {
			// Delete source works (cascades source scrape_jobs & source user_work_states).
			if _, err := q.DeleteWorksByIDs(ctx, sourceIDsAll); err != nil {
				return err
			}
		}

		// Batch-load target files once after every source's library_books row moved.
		targetList := make([]db.Work, 0, len(targetOrder))
		for _, tID := range targetOrder {
			targetList = append(targetList, targetWorks[tID])
		}
		filesByWork, err := loadLibraryFilesByWorksTx(ctx, q, targetList)
		if err != nil {
			return err
		}
		for _, item := range merges {
			tID := strings.TrimSpace(item.TargetWorkId)
			target := targetWorks[tID]
			// Retain ONLY target's original pinned_hash ([R2-3]), updating metadata + primary_hash in one UPDATE.
			target.PrimaryHash, target.PinnedHash = PickBestWorkFile(filesByWork[tID], targetPins[tID])
			target.UpdatedAt = now
			if err := q.UpdateWorkMetadata(ctx, updateWorkParams(&target)); err != nil {
				return err
			}

			coverMode := workCoverPropagateMode(&target)
			if err := propagateWork(ctx, q, &target, "", "", now, coverMode); err != nil {
				return err
			}

			if s.autoScrape && hasEmptyUnlockedFields(&target) {
				if err := q.EnqueueScrapeJob(ctx, db.EnqueueScrapeJobParams{
					WorkID:      tID,
					NextRunAt:   now,
					UpdatedAt:   now,
					StaleBefore: now - scrapeJobLeaseMs,
				}); err != nil {
					return err
				}
				queuedScrape = true
			}
		}

		affectedUsers := make([]string, 0, len(syncTargetsByUser))
		for uid := range syncTargetsByUser {
			affectedUsers = append(affectedUsers, uid)
		}
		slices.Sort(affectedUsers)
		for _, uid := range affectedUsers {
			if err := SyncWorkStatesTx(ctx, q, uid, syncTargetsByUser[uid], now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		unlock()
		return model.MergeWorksResponse{}, err
	}

	// Strictly after Tx commit (and still holding work locks): clean up superseded source covers.
	for _, c := range coversToDelete {
		s.deleteBlobBestEffort(c.key)
		s.evictCoverCache(c.key, c.hash)
	}
	unlock()

	if queuedScrape {
		s.WakeScrape()
	}

	items, err := s.getWorksOrdered(ctx, userID, targetOrder, true)
	if err != nil {
		return model.MergeWorksResponse{}, err
	}
	return model.MergeWorksResponse{
		Items:       items,
		MergedWorks: totalMerged,
	}, nil
}

// mergeWorkFieldsFromSource complements semantically empty UNLOCKED fields of dst from src (tags are
// unioned only when tags is unlocked on dst; locks and field_sources from src are carried over ONLY for
// fields actually adopted from src). Reports whether src.CoverFile was zero-copy adopted by dst.
func mergeWorkFieldsFromSource(dst, src *db.Work) (adoptedCover bool) {
	dstLocks := decodeFields(dst.LockedFields)
	srcLocks := decodeFields(src.LockedFields)
	dstSources := DecodeFieldSources(dst.FieldSources)
	srcSources := DecodeFieldSources(src.FieldSources)
	isDstLocked := func(f model.MetadataField) bool {
		return slices.Contains(dstLocks, f)
	}
	adoptMeta := func(f model.MetadataField) {
		if slices.Contains(srcLocks, f) {
			dstLocks = append(dstLocks, f)
		}
		if s := srcSources[string(f)]; s != "" {
			dstSources[string(f)] = s
		}
	}

	if !isDstLocked(model.MetadataFieldTitle) && empty(dst, model.MetadataFieldTitle) && !empty(src, model.MetadataFieldTitle) {
		dst.Title = src.Title
		adoptMeta(model.MetadataFieldTitle)
	}
	if !isDstLocked(model.MetadataFieldAuthors) && empty(dst, model.MetadataFieldAuthors) && !empty(src, model.MetadataFieldAuthors) {
		dst.Authors = src.Authors
		adoptMeta(model.MetadataFieldAuthors)
	}
	if !isDstLocked(model.MetadataFieldSeries) && empty(dst, model.MetadataFieldSeries) && !empty(src, model.MetadataFieldSeries) {
		dst.Series = src.Series
		adoptMeta(model.MetadataFieldSeries)
	}
	if !isDstLocked(model.MetadataFieldSeriesIndex) && !(isDstLocked(model.MetadataFieldSeries) && empty(dst, model.MetadataFieldSeries)) &&
		empty(dst, model.MetadataFieldSeriesIndex) && !empty(src, model.MetadataFieldSeriesIndex) {
		v := *src.SeriesIndex
		dst.SeriesIndex = &v
		adoptMeta(model.MetadataFieldSeriesIndex)
	}
	if !isDstLocked(model.MetadataFieldDescription) && empty(dst, model.MetadataFieldDescription) && !empty(src, model.MetadataFieldDescription) {
		dst.Description = src.Description
		adoptMeta(model.MetadataFieldDescription)
	}
	if !isDstLocked(model.MetadataFieldPublisher) && empty(dst, model.MetadataFieldPublisher) && !empty(src, model.MetadataFieldPublisher) {
		dst.Publisher = src.Publisher
		adoptMeta(model.MetadataFieldPublisher)
	}
	if !isDstLocked(model.MetadataFieldPublished) && empty(dst, model.MetadataFieldPublished) && !empty(src, model.MetadataFieldPublished) {
		dst.Published = src.Published
		adoptMeta(model.MetadataFieldPublished)
	}
	if !isDstLocked(model.MetadataFieldLanguage) && empty(dst, model.MetadataFieldLanguage) && !empty(src, model.MetadataFieldLanguage) {
		dst.Language = src.Language
		adoptMeta(model.MetadataFieldLanguage)
	}
	if !isDstLocked(model.MetadataFieldIsbn) && empty(dst, model.MetadataFieldIsbn) && !empty(src, model.MetadataFieldIsbn) {
		dst.Isbn = src.Isbn
		adoptMeta(model.MetadataFieldIsbn)
	}

	// Union non-placeholder tags preserving dst order first, ONLY when tags is not locked on dst.
	if !isDstLocked(model.MetadataFieldTags) {
		dstWasEmpty := empty(dst, model.MetadataFieldTags)
		dstTags := decodeList(dst.Tags)
		srcTags := decodeList(src.Tags)
		var meaningfulSrc []string
		for _, t := range srcTags {
			if !IsPlaceholderTag(t) {
				meaningfulSrc = append(meaningfulSrc, t)
			}
		}
		if len(meaningfulSrc) > 0 {
			mergedTags := cleanList(append(dstTags, meaningfulSrc...))
			if len(mergedTags) > len(dstTags) {
				dst.Tags = encodeList(mergedTags)
				if slices.Contains(srcLocks, model.MetadataFieldTags) {
					dstLocks = append(dstLocks, model.MetadataFieldTags)
				}
				if s := srcSources[string(model.MetadataFieldTags)]; s != "" && (dstWasEmpty || dstSources[string(model.MetadataFieldTags)] == "") {
					dstSources[string(model.MetadataFieldTags)] = s
				}
			}
		}
	}

	if !isDstLocked(model.MetadataFieldWorkType) && empty(dst, model.MetadataFieldWorkType) && !empty(src, model.MetadataFieldWorkType) {
		dst.WorkType = src.WorkType
		adoptMeta(model.MetadataFieldWorkType)
	}
	if !isDstLocked(model.MetadataFieldWorkType) && dst.Webnovel == nil && src.Webnovel != nil && dst.WorkType == string(model.WorkTypeWebnovel) {
		cp := *src.Webnovel
		dst.Webnovel = &cp
	}
	if !isDstLocked(model.MetadataFieldCover) && empty(dst, model.MetadataFieldCover) && !empty(src, model.MetadataFieldCover) {
		dst.CoverFile = src.CoverFile
		dst.CoverHash = src.CoverHash
		adoptedCover = true
		adoptMeta(model.MetadataFieldCover)
	}
	if dst.MetadataSource == "" && src.MetadataSource != "" {
		dst.MetadataSource = src.MetadataSource
	}
	if !isDstLocked(model.MetadataFieldWorkType) && dst.Isbn != "" && empty(dst, model.MetadataFieldWorkType) {
		dst.WorkType = string(model.WorkTypePublished)
	}
	dst.LockedFields = encodeFields(dstLocks)
	dst.FieldSources = EncodeFieldSources(dstSources)
	refreshWorkNorms(dst)
	return adoptedCover
}
