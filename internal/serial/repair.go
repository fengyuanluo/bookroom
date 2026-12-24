package serial

import (
	"context"
	"time"

	"bookroom/internal/apperr"
)

// CompressChaptersReport summarizes serial_chapters compression before and after repair.
type CompressChaptersReport struct {
	TotalChapters         int
	PlaintextBefore       int
	PlaintextAfter        int
	CompressedChapters    int
	SkippedIncompressible int
	RawBytesBefore        int64
	StoredBytesAfter      int64
	VacuumRan             bool
}

// CompressStockChapters transparently compresses uncompressed plaintext rows in serial_chapters
// using CompressChapterPayload (BRGZ: gzip) in short write-transaction batches.
func (s *Service) CompressStockChapters(ctx context.Context, dryRun, vacuum bool) (CompressChaptersReport, error) {
	var rep CompressChaptersReport
	if s == nil || s.st == nil {
		return rep, nil
	}
	if !s.repairRunning.CompareAndSwap(false, true) {
		return rep, apperr.Conflict("serial: chapter compression repair already in progress")
	}
	defer s.repairRunning.Store(false)

	if err := s.st.R.QueryRowContext(ctx, `
SELECT COUNT(*),
       COALESCE(SUM(CASE WHEN LENGTH(clean_xhtml) > 0 AND CAST(SUBSTR(clean_xhtml, 1, 5) AS BLOB) != X'4252475A3A' THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(LENGTH(clean_xhtml)), 0)
FROM serial_chapters`).Scan(&rep.TotalChapters, &rep.PlaintextBefore, &rep.RawBytesBefore); err != nil {
		return rep, err
	}
	rep.StoredBytesAfter = rep.RawBytesBefore
	rep.PlaintextAfter = rep.PlaintextBefore

	type chapterRow struct {
		workID     string
		chapterIdx int
		raw        []byte
	}
	type chapterUpdate struct {
		workID     string
		chapterIdx int
		compressed []byte
		savedBytes int64
	}

	var savedTotal int64
	cursorWorkID := ""
	cursorChapterIdx := -1
	for {
		rows, err := s.st.R.QueryContext(ctx, `
SELECT work_id, chapter_idx, clean_xhtml
FROM serial_chapters
WHERE (work_id > ? OR (work_id = ? AND chapter_idx > ?))
  AND LENGTH(clean_xhtml) > 0
  AND CAST(SUBSTR(clean_xhtml, 1, 5) AS BLOB) != X'4252475A3A'
ORDER BY work_id ASC, chapter_idx ASC
LIMIT ?`, cursorWorkID, cursorWorkID, cursorChapterIdx, serialChaptersBatchSize)
		if err != nil {
			return rep, err
		}
		var batch []chapterRow
		for rows.Next() {
			var r chapterRow
			if err := rows.Scan(&r.workID, &r.chapterIdx, &r.raw); err != nil {
				_ = rows.Close()
				return rep, err
			}
			batch = append(batch, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return rep, err
		}
		_ = rows.Close()
		if len(batch) == 0 {
			break
		}
		last := batch[len(batch)-1]
		cursorWorkID = last.workID
		cursorChapterIdx = last.chapterIdx

		var updates []chapterUpdate
		for _, r := range batch {
			comp := CompressChapterPayload(r.raw)
			if !IsCompressedChapterPayload(comp) {
				rep.SkippedIncompressible++
				continue
			}
			diff := int64(len(r.raw) - len(comp))
			if diff <= 0 {
				rep.SkippedIncompressible++
				continue
			}
			updates = append(updates, chapterUpdate{
				workID:     r.workID,
				chapterIdx: r.chapterIdx,
				compressed: comp,
				savedBytes: diff,
			})
		}

		if len(updates) > 0 {
			if !dryRun {
				writeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				err := func() error {
					defer cancel()
					tx, err := s.st.W.BeginTx(writeCtx, nil)
					if err != nil {
						return err
					}
					defer func() { _ = tx.Rollback() }()
					stmt, err := tx.PrepareContext(writeCtx, `UPDATE serial_chapters SET clean_xhtml = ? WHERE work_id = ? AND chapter_idx = ?`)
					if err != nil {
						return err
					}
					defer stmt.Close()
					for _, u := range updates {
						if _, err := stmt.ExecContext(writeCtx, u.compressed, u.workID, u.chapterIdx); err != nil {
							return err
						}
					}
					return tx.Commit()
				}()
				if err != nil {
					return rep, err
				}
			}
			rep.CompressedChapters += len(updates)
			for _, u := range updates {
				savedTotal += u.savedBytes
			}
		}
	}

	rep.StoredBytesAfter = max(0, rep.RawBytesBefore-savedTotal)
	rep.PlaintextAfter = max(0, rep.PlaintextBefore-rep.CompressedChapters)

	if vacuum && !dryRun && rep.CompressedChapters > 0 {
		vacCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		if _, err := s.st.W.ExecContext(vacCtx, `VACUUM`); err != nil {
			return rep, err
		}
		rep.VacuumRan = true
	}
	return rep, nil
}
