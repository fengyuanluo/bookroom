package store

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

var migration00007 = goose.NewGoMigration(
	7,
	&goose.GoFunc{RunTx: backfillWorkNormsTx},
	&goose.GoFunc{RunTx: downWorkNormsTx},
)

func downWorkNormsTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE works SET norm_title = '', norm_author = ''`)
	return err
}

func backfillWorkNormsTx(ctx context.Context, tx *sql.Tx) error {
	type workNormRow struct {
		id      string
		title   string
		authors string
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, title, authors FROM works`)
	if err != nil {
		return err
	}
	var works []workNormRow
	for rows.Next() {
		var r workNormRow
		if err := rows.Scan(&r.id, &r.title, &r.authors); err != nil {
			_ = rows.Close()
			return err
		}
		works = append(works, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	if len(works) > 0 {
		stmt, err := tx.PrepareContext(ctx, `UPDATE works SET norm_title = ?, norm_author = ? WHERE id = ?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, w := range works {
			nt := NormWorkTitle(w.title)
			na := NormWorkAuthorsJSON(w.authors)
			if _, err := stmt.ExecContext(ctx, nt, na, w.id); err != nil {
				return err
			}
		}
	}

	type stateShelfRow struct {
		userID string
		workID string
		shelf  string
	}
	sRows, err := tx.QueryContext(ctx, `SELECT user_id, work_id, group_name FROM user_work_states WHERE group_name != ''`)
	if err != nil {
		return err
	}
	var dirtyShelves []stateShelfRow
	for sRows.Next() {
		var r stateShelfRow
		if err := sRows.Scan(&r.userID, &r.workID, &r.shelf); err != nil {
			_ = sRows.Close()
			return err
		}
		normed := NormalizeShelf(r.shelf)
		if normed != r.shelf {
			r.shelf = normed
			dirtyShelves = append(dirtyShelves, r)
		}
	}
	if err := sRows.Err(); err != nil {
		_ = sRows.Close()
		return err
	}
	if err := sRows.Close(); err != nil {
		return err
	}

	if len(dirtyShelves) > 0 {
		stmt, err := tx.PrepareContext(ctx, `UPDATE user_work_states SET group_name = ? WHERE user_id = ? AND work_id = ?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, r := range dirtyShelves {
			if _, err := stmt.ExecContext(ctx, r.shelf, r.userID, r.workID); err != nil {
				return err
			}
		}
	}
	return nil
}
