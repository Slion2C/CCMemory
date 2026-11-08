-- Device-side handoff progress (#78). The source preflight reports the
-- normalized repository and commit the target must match; both sides record
-- their result before the source is allowed to stop.
ALTER TABLE handoffs ADD COLUMN source_cwd TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN source_repo_key TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN source_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN source_preflight TEXT NOT NULL DEFAULT '' CHECK (source_preflight IN ('', 'passed', 'failed'));
ALTER TABLE handoffs ADD COLUMN source_preflight_message TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN target_preflight TEXT NOT NULL DEFAULT '' CHECK (target_preflight IN ('', 'passed', 'failed'));
ALTER TABLE handoffs ADD COLUMN target_preflight_message TEXT NOT NULL DEFAULT '';

-- Add device report actions to the append-only audit trail. SQLite cannot
-- widen a CHECK constraint in place, so rebuild the table and copy the rows.
DROP INDEX IF EXISTS handoff_events_handoff;
ALTER TABLE handoff_events RENAME TO handoff_events_old;
CREATE TABLE handoff_events (
    id TEXT PRIMARY KEY,
    handoff_id TEXT NOT NULL,
    action TEXT NOT NULL CHECK (action IN (
        'created', 'cancelled', 'preflight_report', 'stop_report'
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
