-- devices.allowed_repos is added by 0003_blobs; backfill it from the pairing code.
UPDATE devices SET allowed_repos = COALESCE(
    (SELECT p.allowed_repos FROM pairing_tokens p
     WHERE p.used_device_id = devices.id AND p.used_at IS NOT NULL
     ORDER BY p.used_at DESC, p.id DESC LIMIT 1), '["*"]')
WHERE role = 'runner';
ALTER TABLE sessions ADD COLUMN repo_key TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN repo_name TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN local_only INTEGER NOT NULL DEFAULT 1 CHECK (local_only IN (0, 1));
CREATE INDEX sessions_repo_key_idx ON sessions(repo_key);

-- JSON preserves the observation as a whole; indexed identity and path columns
-- support repository lookup without using local paths as global keys.
CREATE TABLE device_workspaces (
    device_id TEXT NOT NULL REFERENCES devices(id),
    cwd TEXT NOT NULL,
    repo_key TEXT NOT NULL,
    observation_json TEXT NOT NULL,
    PRIMARY KEY (device_id, cwd)
);
CREATE INDEX device_workspaces_repo_key_idx ON device_workspaces(repo_key);
