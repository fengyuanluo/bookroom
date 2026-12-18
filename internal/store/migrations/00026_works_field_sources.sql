-- +goose Up
ALTER TABLE works ADD COLUMN field_sources TEXT NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE works DROP COLUMN field_sources;
