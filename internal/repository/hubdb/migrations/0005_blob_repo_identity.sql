-- Persist the repository identity captured when a blob reference or upload
-- is created. Empty values preserve rows created before identity tracking;
-- restricted callers must never authorize those legacy rows.
ALTER TABLE blob_refs ADD COLUMN repo_key TEXT NOT NULL DEFAULT '';
ALTER TABLE blob_uploads ADD COLUMN repo_key TEXT NOT NULL DEFAULT '';

-- Make the captured identity part of the reference key so the same content
-- and presentation fields can remain separately owned after a re-pair.
CREATE TABLE blob_refs_with_repo_key (
    sha256 TEXT NOT NULL REFERENCES blob_objects(sha256) ON DELETE CASCADE,
    repo_key TEXT NOT NULL DEFAULT '',
    project TEXT NOT NULL,
    session_key TEXT NOT NULL DEFAULT '',
    owner_device_id TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL DEFAULT 'generic',
    created_at TEXT NOT NULL,
    PRIMARY KEY (sha256, repo_key, project, session_key, owner_device_id, kind)
);
INSERT INTO blob_refs_with_repo_key
    (sha256, repo_key, project, session_key, owner_device_id, kind, created_at)
    SELECT sha256, repo_key, project, session_key, owner_device_id, kind, created_at
    FROM blob_refs;
DROP INDEX blob_refs_project_idx;
DROP INDEX blob_refs_owner_idx;
DROP TABLE blob_refs;
ALTER TABLE blob_refs_with_repo_key RENAME TO blob_refs;
CREATE INDEX blob_refs_repo_key_idx ON blob_refs(repo_key, sha256);
CREATE INDEX blob_refs_project_idx ON blob_refs(project, sha256);
CREATE INDEX blob_refs_owner_idx ON blob_refs(owner_device_id, sha256);
CREATE INDEX blob_uploads_repo_key_idx ON blob_uploads(repo_key, sha256, expires_at);
