-- Execution snapshots are normalized by migrateExecutionEntities in this
-- transaction before the old tables are removed. Never reinterpret the legacy
-- file-head fingerprint as a record-chain checkpoint.
CREATE TABLE protocol_entity_ids (
    kind TEXT NOT NULL,
    id TEXT NOT NULL,
    lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id),
    PRIMARY KEY (kind,id)
);
-- Presentation/operation progress is outside the primitive protocol state.
CREATE TABLE execution_operation_journal (
    lineage_id TEXT PRIMARY KEY REFERENCES protocol_lineages(lineage_id),
    progress_json TEXT NOT NULL
);
