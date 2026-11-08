-- Summary-stage audit actions (#79). SQLite cannot widen a CHECK constraint in
-- place, so rebuild the append-only trail and copy the existing rows.
DROP INDEX IF EXISTS handoff_events_handoff;
ALTER TABLE handoff_events RENAME TO handoff_events_old;
CREATE TABLE handoff_events (
    id TEXT PRIMARY KEY,
    handoff_id TEXT NOT NULL,
    action TEXT NOT NULL CHECK (action IN (
        'created', 'cancelled', 'preflight_report', 'stop_report',
        'summary_report', 'regenerated'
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
