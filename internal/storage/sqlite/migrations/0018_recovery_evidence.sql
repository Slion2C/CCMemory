-- Recovery evidence. Additive only: no existing row is read, rewritten or backfilled, and
-- no default key, profile or task is created. protocol_lineages.state_json is not changed.
-- Each *_json column is the canonical JSON of its record. Storage keeps the first write as is.

-- Public keys trusted to sign attestations. A public key has one ID, so a revoked key
-- cannot be re-registered under a new ID.
CREATE TABLE protocol_recovery_trust_keys (
    key_id TEXT PRIMARY KEY,
    verifier_id TEXT NOT NULL,
    public_key BLOB NOT NULL UNIQUE CHECK (length(public_key) = 32),
    state_json TEXT NOT NULL
);

-- Recovery profiles. A row is fixed per (profile_id, profile_version).
CREATE TABLE protocol_recovery_profiles (
    profile_id TEXT NOT NULL,
    profile_version TEXT NOT NULL,
    state_json TEXT NOT NULL,
    PRIMARY KEY (profile_id, profile_version)
);

-- One row per recovery task. The row keeps the full challenge, including the nonce.
-- nonce_sha256 is UNIQUE, so a nonce is never issued twice, even after its task is terminal.
CREATE TABLE protocol_recovery_challenges (
    task_id TEXT PRIMARY KEY,
    lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id) ON DELETE CASCADE,
    checkpoint_id TEXT NOT NULL,
    target_device_id TEXT NOT NULL,
    key_id TEXT NOT NULL REFERENCES protocol_recovery_trust_keys(key_id),
    profile_id TEXT NOT NULL,
    profile_version TEXT NOT NULL,
    nonce_sha256 TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK (state IN ('issued', 'accepted', 'failed', 'unproven', 'rejected', 'expired')),
    state_json TEXT NOT NULL,
    FOREIGN KEY (profile_id, profile_version) REFERENCES protocol_recovery_profiles(profile_id, profile_version)
);
CREATE INDEX protocol_recovery_challenges_lineage_idx ON protocol_recovery_challenges(lineage_id, target_device_id);

-- Authenticated, passed attestations. Each task has at most one acceptance. Several
-- acceptances may share a checkpoint when their targets differ.
CREATE TABLE protocol_recovery_acceptances (
    acceptance_id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL UNIQUE REFERENCES protocol_recovery_challenges(task_id),
    lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id) ON DELETE CASCADE,
    checkpoint_id TEXT NOT NULL,
    target_device_id TEXT NOT NULL,
    state_json TEXT NOT NULL
);
CREATE INDEX protocol_recovery_acceptances_lineage_idx ON protocol_recovery_acceptances(lineage_id, checkpoint_id);

-- Append-only audit of every revocation. The table has no foreign key, so the audit
-- trail survives a lineage delete. Storage has no UPDATE or DELETE path for this table.
CREATE TABLE protocol_recovery_revocations (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL CHECK (kind IN ('trust_key', 'profile', 'acceptance')),
    target_id TEXT NOT NULL,
    target_version TEXT NOT NULL DEFAULT '',
    lineage_id TEXT NOT NULL DEFAULT '',
    revoked_at TEXT NOT NULL,
    reason TEXT NOT NULL
);

-- Objects an acceptance depends on. RESTRICT makes each pin a GC barrier, as
-- protocol_live_pins does.
CREATE TABLE protocol_recovery_pins (
    acceptance_id TEXT NOT NULL REFERENCES protocol_recovery_acceptances(acceptance_id) ON DELETE CASCADE,
    lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id) ON DELETE CASCADE,
    sha256 TEXT NOT NULL REFERENCES blob_objects(sha256) ON DELETE RESTRICT,
    PRIMARY KEY (acceptance_id, sha256)
);
CREATE INDEX protocol_recovery_pins_sha_idx ON protocol_recovery_pins(sha256);
