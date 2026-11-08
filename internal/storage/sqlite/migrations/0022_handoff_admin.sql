-- Hub administrator handoff requests carry a client idempotency key. The
-- partial unique index makes a retried request resolve to the same record
-- instead of creating a second active handoff. Empty keys stay unconstrained.
ALTER TABLE handoffs ADD COLUMN request_id TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX handoffs_request_id ON handoffs(request_id) WHERE request_id <> '';

-- Append-only audit for administrator actions on a handoff. The table has no
-- foreign key: deleting a source or target lineage cascades the handoff record
-- away, but the audit trail stays. Storage has no UPDATE or DELETE path for
-- this table.
CREATE TABLE IF NOT EXISTS handoff_events (
    id TEXT PRIMARY KEY,
    handoff_id TEXT NOT NULL,
    action TEXT NOT NULL CHECK (action IN ('created', 'cancelled')),
    actor_id TEXT NOT NULL DEFAULT '',
    device_id TEXT NOT NULL DEFAULT '',
    from_status TEXT NOT NULL DEFAULT '',
    to_status TEXT NOT NULL DEFAULT '',
    failure_code TEXT NOT NULL DEFAULT '',
    summary_sha256 TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS handoff_events_handoff ON handoff_events(handoff_id, created_at);
