package store

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/pressly/goose/v3"

	"bookroom/internal/legado/domain"
)

// migration00021 removes existing Legado book sources that BookRoom cannot execute
// (non-text/file bookSourceType such as audio/image/video, or rules that require a
// WebView / headless browser). Approved as a one-time cleanup migration; the down
// migration is a no-op because deleted sources cannot be reconstructed.
var migration00021 = goose.NewGoMigration(
	21,
	&goose.GoFunc{RunTx: cleanupUnsupportedLegadoSourcesTx},
	&goose.GoFunc{RunTx: noopDownCleanupUnsupportedLegadoSourcesTx},
)

func noopDownCleanupUnsupportedLegadoSourcesTx(_ context.Context, _ *sql.Tx) error {
	return nil
}

func cleanupUnsupportedLegadoSourcesTx(ctx context.Context, tx *sql.Tx) error {
	type victim struct {
		id  string
		url string
	}
	rows, err := tx.QueryContext(ctx, `SELECT source_id, book_source_url, book_source_type, raw_json FROM legado_sources`)
	if err != nil {
		return err
	}
	var victims []victim
	var typeCount, browserCount int
	for rows.Next() {
		var id, srcURL, raw string
		var srcType int
		if err := rows.Scan(&id, &srcURL, &srcType, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		if srcType != 0 && srcType != 3 {
			victims = append(victims, victim{id: id, url: srcURL})
			typeCount++
			continue
		}
		if _, reqBrowser := domain.DetectBrowserFeatureInSourceJSON([]byte(raw)); reqBrowser {
			victims = append(victims, victim{id: id, url: srcURL})
			browserCount++
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, v := range victims {
		if _, err := tx.ExecContext(ctx, `DELETE FROM legado_book_vars WHERE source_id = ?`, v.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM legado_rule_sub_conflicts WHERE book_source_url = ?`, v.url); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM legado_sources WHERE source_id = ?`, v.id); err != nil {
			return err
		}
	}
	slog.Info("legado migration 00021: deleted unsupported book sources",
		"deleted", len(victims),
		"unsupported_type", typeCount,
		"requires_browser", browserCount,
	)
	return nil
}
