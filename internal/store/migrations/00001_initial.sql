-- +goose Up
CREATE TABLE cursors (
    stream_key TEXT PRIMARY KEY,
    seq INTEGER NOT NULL,
    witnessed_at_us INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL
);

CREATE TABLE processed_events (
    event_key TEXT PRIMARY KEY,
    event_type TEXT NOT NULL,
    ticket_uri TEXT NOT NULL,
    status TEXT NOT NULL,
    error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_processed_events_ticket_uri ON processed_events (ticket_uri);

CREATE TABLE pr_sessions (
    ticket_uri TEXT PRIMARY KEY,
    repo_did TEXT NOT NULL,
    ticket_rkey TEXT NOT NULL,
    acp_session_id TEXT NOT NULL,
    workspace_path TEXT NOT NULL,
    harness_command TEXT NOT NULL,
    last_patch_cid TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);

CREATE TABLE repo_cache (
    repo_did TEXT PRIMARY KEY,
    owner_did TEXT NOT NULL,
    slug TEXT NOT NULL,
    name TEXT NOT NULL,
    knot_host TEXT NOT NULL DEFAULT '',
    visibility TEXT NOT NULL DEFAULT 'public',
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_repo_cache_owner_slug ON repo_cache (owner_did, slug);

-- +goose Down
DROP INDEX IF EXISTS idx_repo_cache_owner_slug;
DROP TABLE IF EXISTS repo_cache;
DROP TABLE IF EXISTS pr_sessions;
DROP INDEX IF EXISTS idx_processed_events_ticket_uri;
DROP TABLE IF EXISTS processed_events;
DROP TABLE IF EXISTS cursors;
