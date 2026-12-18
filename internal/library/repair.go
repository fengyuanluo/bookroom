package library

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"bookroom/internal/model"
	"bookroom/internal/store/db"
)

// CleanStockReport summarizes stock metadata counts before and after normalization.
type CleanStockReport struct {
	WorksTotal               int
	WorksWithCoreGapsBefore  int
	WorksWithCoreGapsAfter   int
	NullTagsBefore           int
	NullTagsAfter            int
	DirtyTagsBefore          int
	DirtyTagsAfter           int
	PlaceholderAuthorsBefore int
	PlaceholderAuthorsAfter  int
	WorksModified            int
	LockedFieldsSkipped      int
	CleanedGapWorkIDs        []string
}

func inspectWorkClean(ctx context.Context, q *db.Queries, w db.Work) (updated db.Work, changed bool, lockedSkipped int, stats struct {
	nullTag         bool
	dirtyTag        bool
	placeholderAuth bool
}) {
	origFilename := ""
	if b, err := q.GetLibraryBook(ctx, w.PrimaryHash); err == nil {
		origFilename = b.OriginalFilename
	}

	locked := decodeFields(w.LockedFields)
	isLocked := func(f model.MetadataField) bool {
		return slices.Contains(locked, f)
	}

	updated = w

	// Inspect and clean tags unless locked.
	rawTrimTags := strings.TrimSpace(w.Tags)
	if rawTrimTags == "" || strings.EqualFold(rawTrimTags, "null") {
		stats.nullTag = true
		if !isLocked(model.MetadataFieldTags) {
			updated.Tags = "[]"
			changed = true
		} else {
			lockedSkipped++
		}
	} else {
		rawList := decodeList(w.Tags)
		res := NormalizeKind("", rawList)
		cleanedTags := encodeList(res.Tags)
		if cleanedTags != w.Tags {
			stats.dirtyTag = true
			if !isLocked(model.MetadataFieldTags) {
				updated.Tags = cleanedTags
				changed = true
				if updated.Language == "" && res.Language != "" && !isLocked(model.MetadataFieldLanguage) {
					updated.Language = res.Language
				}
				if updated.Published == "" && res.Published != "" && !isLocked(model.MetadataFieldPublished) {
					updated.Published = res.Published
				}
				if updated.WorkType == string(model.WorkTypeWebnovel) && !isLocked(model.MetadataFieldWorkType) &&
					(res.WebnovelStatus != "" || res.LatestUpdate != "") {
					var wn model.WebnovelInfo
					if updated.Webnovel != nil && strings.TrimSpace(*updated.Webnovel) != "" {
						_ = json.Unmarshal([]byte(*updated.Webnovel), &wn)
					}
					if wn.Status == nil && res.WebnovelStatus != "" {
						st := model.WebnovelInfoStatus(res.WebnovelStatus)
						wn.Status = &st
					}
					if wn.LatestUpdate == nil && res.LatestUpdate != "" {
						wn.LatestUpdate = new(res.LatestUpdate)
					}
					if buf, err := json.Marshal(&wn); err == nil {
						s := string(buf)
						updated.Webnovel = &s
					}
				}
			} else {
				lockedSkipped++
			}
		}
	}

	// Inspect and clean authors unless locked.
	rawTrimAuth := strings.TrimSpace(w.Authors)
	if rawTrimAuth == "" || strings.EqualFold(rawTrimAuth, "null") {
		stats.placeholderAuth = true
		if !isLocked(model.MetadataFieldAuthors) {
			updated.Authors = "[]"
			changed = true
		} else {
			lockedSkipped++
		}
	} else {
		rawAuthors := decodeList(w.Authors)
		cleanedAuthors := NormalizeAuthors(rawAuthors, "", w.Title, origFilename)
		encodedAuthors := encodeList(cleanedAuthors)
		if encodedAuthors != w.Authors {
			stats.placeholderAuth = true
			if !isLocked(model.MetadataFieldAuthors) {
				updated.Authors = encodedAuthors
				changed = true
			} else {
				lockedSkipped++
			}
		}
	}

	return updated, changed, lockedSkipped, stats
}

// CleanStockMetadata scans all works and cleans malformed tags ("null", multi-line blobs,
// format noise) and placeholder/filename authors, respecting locked_fields.
// When dryRun is true it computes exact before/after counts without writing SQLite.
func (s *Service) CleanStockMetadata(ctx context.Context, dryRun bool) (CleanStockReport, error) {
	var rep CleanStockReport
	rows, err := s.st.R.QueryContext(ctx, `SELECT id FROM works ORDER BY updated_at DESC, id ASC`)
	if err != nil {
		return rep, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return rep, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return rep, err
	}
	_ = rows.Close()

	rep.WorksTotal = len(ids)
	type pendingUpdate struct {
		w   db.Work
		gap bool
	}
	var updates []pendingUpdate

	for _, id := range ids {
		w, err := s.st.Q.GetWork(ctx, id)
		if err != nil {
			continue
		}
		gapBefore := HasCoreMetadataGaps(&w)
		if gapBefore {
			rep.WorksWithCoreGapsBefore++
		}
		cand, changed, lockedSkipped, st := inspectWorkClean(ctx, s.st.Q, w)
		rep.LockedFieldsSkipped += lockedSkipped
		if st.nullTag {
			rep.NullTagsBefore++
		}
		if st.dirtyTag {
			rep.DirtyTagsBefore++
		}
		if st.placeholderAuth {
			rep.PlaceholderAuthorsBefore++
		}

		after := w
		if changed {
			after = cand
			refreshWorkNorms(&after)
			rep.WorksModified++
		}
		if dryRun {
			_, _, _, afterSt := inspectWorkClean(ctx, s.st.Q, after)
			if afterSt.nullTag {
				rep.NullTagsAfter++
			}
			if afterSt.dirtyTag {
				rep.DirtyTagsAfter++
			}
			if afterSt.placeholderAuth {
				rep.PlaceholderAuthorsAfter++
			}
			if HasCoreMetadataGaps(&after) {
				rep.WorksWithCoreGapsAfter++
				if changed {
					rep.CleanedGapWorkIDs = append(rep.CleanedGapWorkIDs, after.ID)
				}
			}
		} else if changed {
			updates = append(updates, pendingUpdate{
				w:   after,
				gap: HasCoreMetadataGaps(&after),
			})
		}
	}

	if dryRun || len(updates) == 0 {
		if !dryRun && len(updates) == 0 {
			rep.NullTagsAfter = rep.NullTagsBefore
			rep.DirtyTagsAfter = rep.DirtyTagsBefore
			rep.PlaceholderAuthorsAfter = rep.PlaceholderAuthorsBefore
			rep.WorksWithCoreGapsAfter = rep.WorksWithCoreGapsBefore
		}
		return rep, nil
	}

	const batchSize = 100
	now := time.Now().UnixMilli()
	for i := 0; i < len(updates); i += batchSize {
		end := min(i+batchSize, len(updates))
		chunk := updates[i:end]
		if err := s.st.Tx(ctx, func(q *db.Queries) error {
			for _, u := range chunk {
				// Re-load inside the write transaction to respect concurrent edits.
				cur, err := q.GetWork(ctx, u.w.ID)
				if err != nil {
					continue
				}
				cand, changed, _, _ := inspectWorkClean(ctx, q, cur)
				if !changed {
					continue
				}
				refreshWorkNorms(&cand)
				cand.UpdatedAt = now
				if err := q.UpdateWorkMetadata(ctx, updateWorkParams(&cand)); err != nil {
					return err
				}
				if err := propagateWork(ctx, q, &cand, "", "", now, 0); err != nil {
					return err
				}
				if HasCoreMetadataGaps(&cand) {
					rep.CleanedGapWorkIDs = append(rep.CleanedGapWorkIDs, cand.ID)
				}
			}
			return nil
		}); err != nil {
			return rep, err
		}
	}

	// Recompute accurate post-repair counters from database.
	var remainingNull int
	_ = s.st.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM works WHERE tags IS NULL OR TRIM(tags) = '' OR LOWER(TRIM(tags)) = 'null'`).Scan(&remainingNull)
	rep.NullTagsAfter = remainingNull

	var dirtyAfter, placeholderAfter, gapsAfter int
	for _, id := range ids {
		w, err := s.st.Q.GetWork(ctx, id)
		if err != nil {
			continue
		}
		if HasCoreMetadataGaps(&w) {
			gapsAfter++
		}
		_, _, _, st := inspectWorkClean(ctx, s.st.Q, w)
		if st.dirtyTag {
			dirtyAfter++
		}
		if st.placeholderAuth {
			placeholderAfter++
		}
	}
	rep.DirtyTagsAfter = dirtyAfter
	rep.PlaceholderAuthorsAfter = placeholderAfter
	rep.WorksWithCoreGapsAfter = gapsAfter
	return rep, nil
}
