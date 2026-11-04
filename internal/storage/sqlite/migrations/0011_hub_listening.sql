-- Runner discovery and explicit listening selection. A selected row points at
-- an existing lineage; it is not a second session or order store.
CREATE TABLE protocol_listening (
    device_id TEXT NOT NULL,
    id TEXT NOT NULL,
    copy_id TEXT NOT NULL DEFAULT '',
    lineage_id TEXT NOT NULL DEFAULT '',
    native_key TEXT NOT NULL,
    repo_key TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    agent TEXT NOT NULL DEFAULT '',
    cwd TEXT NOT NULL DEFAULT '',
    selected INTEGER NOT NULL DEFAULT 0,
    present INTEGER NOT NULL DEFAULT 1,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (device_id, id)
);
CREATE INDEX protocol_listening_lineage ON protocol_listening(lineage_id);
