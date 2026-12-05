-- +goose Up
ALTER TABLE pr_sessions ADD COLUMN summary_comment_rkey TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_sessions ADD COLUMN summary_comment_uri TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_sessions ADD COLUMN paused INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE pr_sessions DROP COLUMN paused;
ALTER TABLE pr_sessions DROP COLUMN summary_comment_uri;
ALTER TABLE pr_sessions DROP COLUMN summary_comment_rkey;
