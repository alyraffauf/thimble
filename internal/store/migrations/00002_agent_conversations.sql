-- +goose Up
CREATE TABLE agent_conversations (
    session_id TEXT PRIMARY KEY,
    ticket_uri TEXT NOT NULL DEFAULT '',
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    messages_json TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_agent_conversations_ticket_uri ON agent_conversations (ticket_uri);

-- +goose Down
DROP INDEX IF EXISTS idx_agent_conversations_ticket_uri;
DROP TABLE IF EXISTS agent_conversations;
