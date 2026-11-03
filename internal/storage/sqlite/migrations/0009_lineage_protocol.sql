-- ADR-0003 protocol foundation. Legacy execution rows remain unchanged.
CREATE TABLE protocol_runtimes (
    device_id TEXT PRIMARY KEY,
    state_json TEXT NOT NULL
);
CREATE TABLE protocol_lineages (
    lineage_id TEXT PRIMARY KEY,
    state_json TEXT NOT NULL
);
CREATE TABLE protocol_copies (
    copy_id TEXT PRIMARY KEY,
    device_id TEXT NOT NULL,
    home_id TEXT NOT NULL,
    file_instance_id TEXT NOT NULL,
    native_key TEXT NOT NULL,
    lineage_id TEXT NOT NULL,
    state_json TEXT NOT NULL
);
-- Retired fork identities are retained, but only one active binding may refer
-- to the same physical instance, even if a client invents another copy ID.
CREATE UNIQUE INDEX protocol_copy_instance ON protocol_copies
    (device_id, home_id, file_instance_id, native_key) WHERE lineage_id <> '';
CREATE TABLE protocol_receipts (
    principal TEXT NOT NULL,
    operation TEXT NOT NULL,
    request_id TEXT NOT NULL,
    receipt_json TEXT NOT NULL,
    PRIMARY KEY (principal, operation, request_id)
);
CREATE TABLE protocol_history (
    lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id),
    record_count INTEGER NOT NULL,
    history_offset INTEGER NOT NULL,
    chain_hash TEXT NOT NULL,
    line TEXT NOT NULL,
    PRIMARY KEY (lineage_id, record_count)
);
-- RESTRICT makes a protocol pin a real GC barrier, not just metadata.
CREATE TABLE protocol_object_pins (
    lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id),
    checkpoint_id TEXT NOT NULL,
    sha256 TEXT NOT NULL REFERENCES blob_objects(sha256) ON DELETE RESTRICT,
    PRIMARY KEY (lineage_id, checkpoint_id, sha256)
);
