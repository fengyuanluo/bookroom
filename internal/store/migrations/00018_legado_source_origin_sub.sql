-- +goose Up
-- Track original inserting subscription per source (`origin_sub_id`) so cleanup/prune
-- never deletes manually added sources later claimed by a subscription, and track
-- cross-subscription URL conflicts so shared sources are preserved and conflicting
-- subscriptions have their ETag/SHA cleared if ownership changes or a row is removed.

ALTER TABLE legado_sources ADD COLUMN origin_sub_id TEXT NOT NULL DEFAULT '';
UPDATE legado_sources SET origin_sub_id = sub_id WHERE sub_id != '' AND origin_sub_id = '';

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
