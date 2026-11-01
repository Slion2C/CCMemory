-- Content-addressed objects, ownership references, resumable uploads, and
-- device-level repository scope. Forward-only: never edit an earlier file.

ALTER TABLE devices ADD COLUMN allowed_repos TEXT NOT NULL DEFAULT '["*"]';

CREATE TABLE blob_objects (
    sha256 TEXT PRIMARY KEY CHECK (length(sha256) = 64),
    size INTEGER NOT NULL CHECK (size >= 0),
    created_at TEXT NOT NULL,
    verified_at TEXT
);

CREATE TABLE blob_refs (
    sha256 TEXT NOT NULL REFERENCES blob_objects(sha256) ON DELETE CASCADE,
    project TEXT NOT NULL,
    session_key TEXT NOT NULL DEFAULT '',
    owner_device_id TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL DEFAULT 'generic',
    created_at TEXT NOT NULL,
    PRIMARY KEY (sha256, project, session_key, owner_device_id, kind)
);
CREATE INDEX blob_refs_project_idx ON blob_refs(project, sha256);
CREATE INDEX blob_refs_owner_idx ON blob_refs(owner_device_id, sha256);

CREATE TABLE blob_uploads (
    upload_id TEXT PRIMARY KEY,
    sha256 TEXT NOT NULL CHECK (length(sha256) = 64),
    size INTEGER NOT NULL CHECK (size >= 0),
    part_size INTEGER NOT NULL CHECK (part_size > 0),
    owner_device_id TEXT NOT NULL DEFAULT '',
    project TEXT NOT NULL,
    session_key TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL DEFAULT 'generic',
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL
);
CREATE INDEX blob_uploads_match_idx
    ON blob_uploads(sha256, owner_device_id, project, session_key, kind, expires_at);
CREATE INDEX blob_uploads_expiry_idx ON blob_uploads(expires_at);

CREATE TABLE blob_parts (
    upload_id TEXT NOT NULL REFERENCES blob_uploads(upload_id) ON DELETE CASCADE,
    part_no INTEGER NOT NULL CHECK (part_no > 0),
    sha256 TEXT NOT NULL CHECK (length(sha256) = 64),
    size INTEGER NOT NULL CHECK (size >= 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (upload_id, part_no)
);
