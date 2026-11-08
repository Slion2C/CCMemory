-- Handoff evidence and one-time audit consolidation (#74–#81 review).
--
-- Turn evidence: the target device now records how the read-only first turn
-- ended (completed/timeout/failed) and whether resume proved the injected
-- message durable. Recovered is the durable guarantee; TurnStatus is evidence,
-- not a pass/fail flag.
ALTER TABLE handoffs ADD COLUMN target_turn_status TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN target_recovered INTEGER NOT NULL DEFAULT 0;

-- Hub-side redaction provenance: the Hub re-applies the shared text rules to
-- every stored summary. The rule version and the marker count it observed are
-- recorded independently of the source device's own redaction metadata.
ALTER TABLE handoffs ADD COLUMN hub_redaction_rule_version TEXT NOT NULL DEFAULT '';
ALTER TABLE handoffs ADD COLUMN hub_redaction_count INTEGER NOT NULL DEFAULT 0;

-- Consolidate handoff_events. Migrations 0022–0025 each rebuilt this table
-- only to widen the action CHECK that SQLite cannot alter in place. They remain
-- immutable applied history. This is the final shape: the action set lives in a
-- lookup table, so a future action is an INSERT into handoff_event_actions and
-- never another table rebuild.
CREATE TABLE IF NOT EXISTS handoff_event_actions (
    action TEXT PRIMARY KEY
);
INSERT OR IGNORE INTO handoff_event_actions(action) VALUES
    ('created'),
    ('cancelled'),
    ('preflight_report'),
    ('stop_report'),
    ('summary_report'),
    ('regenerated'),
    ('confirmed'),
    ('target_report'),
    ('retried');

DROP INDEX IF EXISTS handoff_events_handoff;
ALTER TABLE handoff_events RENAME TO handoff_events_old;
CREATE TABLE handoff_events (
    id TEXT PRIMARY KEY,
    handoff_id TEXT NOT NULL,
    action TEXT NOT NULL REFERENCES handoff_event_actions(action),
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
