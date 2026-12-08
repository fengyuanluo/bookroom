-- +goose Up
CREATE INDEX IF NOT EXISTS works_norm_title ON works (norm_title) WHERE norm_title != '';
CREATE INDEX IF NOT EXISTS works_norm_author ON works (norm_author) WHERE norm_author != '';

-- +goose Down
DROP INDEX IF EXISTS works_norm_author;
DROP INDEX IF EXISTS works_norm_title;
