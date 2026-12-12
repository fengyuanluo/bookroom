-- +goose Up
-- Materialize `has_login_url` and `weight` from raw_json to support Legado needLogin filter
-- and smart (weight) sorting in ListSourcesSummary without per-row json_extract scans.
ALTER TABLE legado_sources ADD COLUMN has_login_url INTEGER NOT NULL DEFAULT 0;
ALTER TABLE legado_sources ADD COLUMN weight INTEGER NOT NULL DEFAULT 0;

UPDATE legado_sources SET
  has_login_url = CASE
    WHEN TRIM(COALESCE(CAST(json_extract(raw_json, '$.loginUrl') AS TEXT), '')) != ''
    THEN 1 ELSE 0
  END,
  weight = COALESCE(CAST(json_extract(raw_json, '$.weight') AS INTEGER), 0);

-- +goose Down
ALTER TABLE legado_sources DROP COLUMN weight;
ALTER TABLE legado_sources DROP COLUMN has_login_url;
