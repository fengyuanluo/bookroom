-- +goose Up
-- Additive schema for full Legado text book sources (type=0/3 + mainJs), RuleSub,
-- ReplaceRule, and crash-safe EPUB3 serial chapter versioning (v2.6 blueprint).
-- Strictly preserves all existing tables and content-addressed library rows.
-- NOTE (timestamp units): legado_sources.updated_at, legado_rule_subs.updated_at,
-- legado_rule_subs.update_ts, and legado_replace_rules.updated_at store UTC Unix seconds
-- (whereas core BookRoom tables store UTC Unix milliseconds; serial_sources/book_versions
-- were converted to milliseconds in 00022_serial_ms_and_indexes.sql).

CREATE TABLE IF NOT EXISTS legado_sources (
  source_id         TEXT PRIMARY KEY,
  book_source_url   TEXT NOT NULL UNIQUE,
  book_source_name  TEXT NOT NULL,
  book_source_group TEXT NOT NULL DEFAULT '',
  book_source_type  INTEGER NOT NULL DEFAULT 0,
  custom_order      INTEGER NOT NULL DEFAULT 0,
  enabled           INTEGER NOT NULL DEFAULT 1,
  enabled_explore   INTEGER NOT NULL DEFAULT 1,
  is_trusted        INTEGER NOT NULL DEFAULT 0,
  sub_id            TEXT NOT NULL DEFAULT '',
  raw_json          TEXT NOT NULL,
  cookies_json      TEXT NOT NULL DEFAULT '{}',
  variables_json    TEXT NOT NULL DEFAULT '{}',
  respond_time      INTEGER NOT NULL DEFAULT 180000,
  last_update_time  INTEGER NOT NULL DEFAULT 0,
  updated_at        INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_legado_sources_order ON legado_sources (enabled, custom_order, book_source_name);

CREATE TABLE IF NOT EXISTS legado_rule_subs (
  id              TEXT PRIMARY KEY,
  name            TEXT NOT NULL,
  url             TEXT NOT NULL UNIQUE,
  type            INTEGER NOT NULL DEFAULT 0,
  custom_order    INTEGER NOT NULL DEFAULT 0,
  auto_update     INTEGER NOT NULL DEFAULT 0,
  update_ts       INTEGER NOT NULL DEFAULT 0,
  update_interval INTEGER NOT NULL DEFAULT 0,
  silent_update   INTEGER NOT NULL DEFAULT 0,
  js              TEXT NOT NULL DEFAULT '',
  show_rule       TEXT NOT NULL DEFAULT '',
  source_url      TEXT NOT NULL DEFAULT '',
  is_trusted      INTEGER NOT NULL DEFAULT 0,
  updated_at      INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS legado_replace_rules (
  id             TEXT PRIMARY KEY,
  name           TEXT NOT NULL,
  group_name     TEXT NOT NULL DEFAULT '',
  pattern        TEXT NOT NULL,
  replacement    TEXT NOT NULL DEFAULT '',
  scope          TEXT NOT NULL DEFAULT '',
  scope_title    INTEGER NOT NULL DEFAULT 0,
  scope_content  INTEGER NOT NULL DEFAULT 1,
  exclude_scope  TEXT NOT NULL DEFAULT '',
  is_enabled     INTEGER NOT NULL DEFAULT 1,
  is_regex       INTEGER NOT NULL DEFAULT 1,
  timeout_ms     INTEGER NOT NULL DEFAULT 50,
  custom_order   INTEGER NOT NULL DEFAULT 0,
  updated_at     INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS serial_sources (
  work_id         TEXT PRIMARY KEY REFERENCES works (id) ON DELETE CASCADE,
  source_id       TEXT NOT NULL,
  book_url        TEXT NOT NULL,
  toc_url         TEXT NOT NULL DEFAULT '',
  chapter_count   INTEGER NOT NULL DEFAULT 0,
  last_checked_at INTEGER NOT NULL DEFAULT 0,
  last_updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS serial_chapters (
  work_id      TEXT NOT NULL REFERENCES works (id) ON DELETE CASCADE,
  chapter_idx  INTEGER NOT NULL,
  title        TEXT NOT NULL,
  chapter_url  TEXT NOT NULL DEFAULT '',
  clean_xhtml  BLOB NOT NULL,
  content_hash TEXT NOT NULL,
  PRIMARY KEY (work_id, chapter_idx)
);

CREATE TABLE IF NOT EXISTS book_versions (
  id            TEXT PRIMARY KEY,
  work_id       TEXT NOT NULL REFERENCES works (id) ON DELETE CASCADE,
  old_hash      TEXT NOT NULL,
  new_hash      TEXT NOT NULL,
  chapter_count INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_book_versions_work ON book_versions (work_id, created_at DESC);

-- +goose Down
DROP TABLE IF EXISTS book_versions;
DROP TABLE IF EXISTS serial_chapters;
DROP TABLE IF EXISTS serial_sources;
DROP TABLE IF EXISTS legado_replace_rules;
DROP TABLE IF EXISTS legado_rule_subs;
DROP TABLE IF EXISTS legado_sources;
