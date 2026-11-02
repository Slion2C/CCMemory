-- Hub session directory and management attributes.
-- Forward-only: later milestones add new files and do not edit this one.

CREATE TABLE devices (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    role TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE sessions (
    device_id TEXT NOT NULL REFERENCES devices(id),
    session_key TEXT NOT NULL,
    agent TEXT NOT NULL,
    native_id TEXT NOT NULL,
    title TEXT NOT NULL,
    cwd TEXT NOT NULL,
    project TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    size INTEGER NOT NULL,
    file_path TEXT NOT NULL,
    home TEXT NOT NULL,
    PRIMARY KEY (device_id, session_key)
);

CREATE TABLE annotations (
    session_key TEXT PRIMARY KEY,
    title TEXT NOT NULL DEFAULT '',
    favorite INTEGER NOT NULL DEFAULT 0 CHECK (favorite IN (0, 1)),
    hidden INTEGER NOT NULL DEFAULT 0 CHECK (hidden IN (0, 1)),
    updated_at TEXT NOT NULL
);

CREATE TABLE scan_roots (
    device_id TEXT NOT NULL REFERENCES devices(id),
    agent TEXT NOT NULL,
    home TEXT NOT NULL,
    PRIMARY KEY (device_id, agent)
);

CREATE TABLE legacy_metadata_imports (
    path TEXT PRIMARY KEY,
    checksum TEXT NOT NULL,
    status TEXT NOT NULL,
    detail TEXT NOT NULL DEFAULT '',
    imported_at TEXT NOT NULL
);
