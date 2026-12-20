-- +goose Up
-- Reset cached RuleSub ETags/hashes so refreshing existing subscriptions ingests
-- previously skipped non-WebView bookSourceType = 1 audio sources (preserving default_enabled).
UPDATE legado_rule_subs SET etag = '', body_sha256 = '';
CREATE INDEX IF NOT EXISTS idx_legado_sources_type_order ON legado_sources (book_source_type, enabled DESC, custom_order, book_source_name);

-- +goose Down
DROP INDEX IF EXISTS idx_legado_sources_type_order;
