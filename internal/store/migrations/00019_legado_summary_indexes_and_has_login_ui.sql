-- +goose Up
-- Materialize `has_login_ui` to avoid per-page json_extract(raw_json) during summary pagination,
-- and add composite indexes matching ListSourcesSummary sort/filter and origin cleanup queries.
ALTER TABLE legado_sources ADD COLUMN has_login_ui INTEGER NOT NULL DEFAULT 0;
UPDATE legado_sources SET has_login_ui = CASE
  WHEN TRIM(COALESCE(CAST(json_extract(raw_json, '$.loginUi') AS TEXT), '')) != ''
    OR INSTR(COALESCE(CAST(json_extract(raw_json, '$.mainJs') AS TEXT), ''), 'loginUi') > 0
  THEN 1 ELSE 0
END;

DROP INDEX IF EXISTS idx_legado_sources_order;
CREATE INDEX IF NOT EXISTS idx_legado_sources_summary_order ON legado_sources (enabled DESC, custom_order, book_source_name);
CREATE INDEX IF NOT EXISTS idx_legado_sources_sub_enabled ON legado_sources (sub_id, enabled);
CREATE INDEX IF NOT EXISTS idx_legado_sources_origin_sub ON legado_sources (origin_sub_id, sub_id, enabled);

-- +goose Down
DROP INDEX IF EXISTS idx_legado_sources_origin_sub;
DROP INDEX IF EXISTS idx_legado_sources_sub_enabled;
DROP INDEX IF EXISTS idx_legado_sources_summary_order;
CREATE INDEX IF NOT EXISTS idx_legado_sources_order ON legado_sources (enabled, custom_order, book_source_name);
ALTER TABLE legado_sources DROP COLUMN has_login_ui;
