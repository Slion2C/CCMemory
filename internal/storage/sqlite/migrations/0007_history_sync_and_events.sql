-- Durable, idempotent history uploads and the SSE event log.
CREATE TABLE session_sync_cursors (
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    session_key TEXT NOT NULL,
    file_head_hash TEXT NOT NULL DEFAULT '',
    committed_offset INTEGER NOT NULL DEFAULT 0,
    synced_records INTEGER NOT NULL DEFAULT 0,
    warnings_json TEXT NOT NULL DEFAULT '[]',
    synced_at TEXT NOT NULL,
    PRIMARY KEY (device_id, session_key)
);

CREATE TABLE session_messages (
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    session_key TEXT NOT NULL,
    repo_key TEXT NOT NULL DEFAULT '',
    line_offset INTEGER NOT NULL,
    line_end_offset INTEGER NOT NULL,
    msg_index INTEGER NOT NULL,
    msg_seq INTEGER NOT NULL,
    role TEXT NOT NULL,
    kind TEXT NOT NULL,
    text TEXT NOT NULL,
    timestamp TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    UNIQUE (device_id, session_key, line_offset, msg_index)
);
CREATE INDEX session_messages_lookup_idx
    ON session_messages(device_id, session_key, msg_seq DESC);

CREATE TABLE hub_events (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    event_type TEXT NOT NULL,
    device_id TEXT NOT NULL,
    session_key TEXT NOT NULL DEFAULT '',
    repo_key TEXT NOT NULL DEFAULT '',
    committed_offset INTEGER NOT NULL DEFAULT 0,
    synced_records INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL
);
CREATE INDEX hub_events_seq_idx ON hub_events(seq);

