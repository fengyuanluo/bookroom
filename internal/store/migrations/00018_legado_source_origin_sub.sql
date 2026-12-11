-- +goose Up
-- Track original inserting subscription per source (`origin_sub_id`) so cleanup/prune
-- never deletes manually added sources later claimed by a subscription, and track
-- cross-subscription URL conflicts so shared sources are preserved and conflicting
-- subscriptions have their ETag/SHA cleared if ownership changes or a row is removed.

-- Note on backfill: existing owned rows (`sub_id != ''`) are backfilled to `origin_sub_id = sub_id`
-- (acceptable because legacy hand-added sources in production have already been cleared; new inserts
-- distinguish manual `origin_sub_id = ''` from subscription inserts `origin_sub_id = sub_id`).
-- Reset saved ETag/body_sha256 on all subscriptions so the next refresh processes feeds once and
-- backfills `legado_rule_sub_conflicts` for shared URLs across existing subscriptions.
ALTER TABLE legado_sources ADD COLUMN origin_sub_id TEXT NOT NULL DEFAULT '';
UPDATE legado_sources SET origin_sub_id = sub_id WHERE sub_id != '' AND origin_sub_id = '';
UPDATE legado_rule_subs SET etag = '', body_sha256 = '';

CREATE TABLE IF NOT EXISTS legado_rule_sub_conflicts (
  book_source_url TEXT NOT NULL,
  sub_id          TEXT NOT NULL,
  PRIMARY KEY (book_source_url, sub_id)
);
CREATE INDEX IF NOT EXISTS idx_legado_rule_sub_conflicts_sub ON legado_rule_sub_conflicts (sub_id);

-- +goose Down
DROP INDEX IF EXISTS idx_legado_rule_sub_conflicts_sub;
DROP TABLE IF EXISTS legado_rule_sub_conflicts;
ALTER TABLE legado_sources DROP COLUMN origin_sub_id;
