-- Objects named by an accepted live batch: its manifest, and for a delta its
-- scope and dependency objects. A separate table from protocol_object_pins,
-- because a live batch ID and a checkpoint ID are different namespaces.
-- RESTRICT makes the pin a real GC barrier, as it is for checkpoints.
CREATE TABLE protocol_live_pins (
    lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id),
    kind TEXT NOT NULL CHECK (kind IN ('projection', 'delta')),
    batch_id TEXT NOT NULL,
    sha256 TEXT NOT NULL REFERENCES blob_objects(sha256) ON DELETE RESTRICT,
    PRIMARY KEY (lineage_id, kind, batch_id, sha256)
);
