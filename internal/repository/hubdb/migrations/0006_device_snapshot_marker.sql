-- Keep an explicit marker so an absent runner snapshot is distinguishable
-- from a complete snapshot that intentionally contains no rows.
CREATE TABLE device_snapshots (
    device_id TEXT PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
    received_at TEXT NOT NULL
);
