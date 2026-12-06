-- +goose Up
CREATE INDEX idx_processed_events_status_updated ON processed_events (status, updated_at);
CREATE INDEX idx_pr_sessions_updated_at ON pr_sessions (updated_at);
CREATE INDEX idx_agent_conversations_updated_at ON agent_conversations (updated_at);
CREATE INDEX idx_repo_cache_updated_at ON repo_cache (updated_at);

CREATE TABLE ticket_body_commands (
    ticket_uri TEXT PRIMARY KEY,
    last_command TEXT NOT NULL DEFAULT '',
    last_cid TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS ticket_body_commands;
DROP INDEX IF EXISTS idx_repo_cache_updated_at;
DROP INDEX IF EXISTS idx_agent_conversations_updated_at;
DROP INDEX IF EXISTS idx_pr_sessions_updated_at;
DROP INDEX IF EXISTS idx_processed_events_status_updated;
