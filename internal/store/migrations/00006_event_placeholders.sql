-- +goose Up
ALTER TABLE processed_events ADD COLUMN placeholder_rkey TEXT NOT NULL DEFAULT '';
ALTER TABLE processed_events ADD COLUMN placeholder_uri TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE processed_events DROP COLUMN placeholder_uri;
ALTER TABLE processed_events DROP COLUMN placeholder_rkey;
