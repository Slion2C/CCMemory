-- Target-session creation and binding (#80). The target lineage is created at
-- confirmation; these columns record the native identity the target Runner
-- proves before the Hub can bind the copy and mark the handoff ready.
ALTER TABLE handoffs ADD COLUMN source_title TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN target_copy_id TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN target_native_key TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN target_thread_id TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN target_home_id TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN target_file_instance_id TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN target_native_path TEXT NOT NULL DEFAULT '';

-- Widen the append-only audit trail for confirmation and target reports.
-- SQLite cannot change a CHECK constraint in place, so rebuild the table.
DROP INDEX IF EXISTS handoff_events_handoff;
ALTER TABLE handoff_events RENAME TO handoff_events_old;
CREATE TABLE handoff_events (
    id TEXT PRIMARY KEY,
    handoff_id TEXT NOT NULL,
    action TEXT NOT NULL CHECK (action IN (
        'created', 'cancelled', 'preflight_report', 'stop_report',
        'summary_report', 'regenerated', 'confirmed', 'target_report', 'retried'
    )),
    actor_id TEXT NOT NULL DEFAULT '',
    device_id TEXT NOT NULL DEFAULT '',
    from_status TEXT NOT NULL DEFAULT '',
    to_status TEXT NOT NULL DEFAULT '',
    failure_code TEXT NOT NULL DEFAULT '',
    summary_sha256 TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
INSERT INTO handoff_events(
    id, handoff_id, action, actor_id, device_id,
    from_status, to_status, failure_code, summary_sha256, created_at
)
SELECT
    id, handoff_id, action, actor_id, device_id,
    from_status, to_status, failure_code, summary_sha256, created_at
FROM handoff_events_old;
DROP TABLE handoff_events_old;
CREATE INDEX handoff_events_handoff ON handoff_events(handoff_id, created_at);
