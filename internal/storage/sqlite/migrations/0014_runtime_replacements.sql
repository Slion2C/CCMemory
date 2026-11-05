CREATE TABLE protocol_runtime_replacements (
    id TEXT PRIMARY KEY,
    device_id TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    used_at TEXT NOT NULL DEFAULT '',
    state_json TEXT NOT NULL
);
CREATE INDEX protocol_runtime_replacements_device_expiry ON protocol_runtime_replacements(device_id, expires_at);
CREATE INDEX protocol_runtime_replacements_expiry ON protocol_runtime_replacements(expires_at);
