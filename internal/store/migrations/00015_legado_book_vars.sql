-- +goose Up
-- NOTE: updated_at stores UTC Unix seconds (matching other legado_* tables).
-- source_id logically references legado_sources(source_id) (kept without FK for legacy compatibility).
CREATE TABLE IF NOT EXISTS legado_book_vars (
    source_id   TEXT NOT NULL,
    book_url    TEXT NOT NULL,
    value       TEXT NOT NULL,
    updated_at  INTEGER NOT NULL,
    PRIMARY KEY (source_id, book_url)
);

CREATE INDEX IF NOT EXISTS idx_legado_book_vars_source_updated
    ON legado_book_vars (source_id, updated_at DESC);

-- +goose Down
DROP TABLE IF EXISTS legado_book_vars;
