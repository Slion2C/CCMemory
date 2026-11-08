-- Cross-agent handoff records (ADR-0006). Summary bodies live in a separate
-- content-addressed tree; this table stores only metadata and provenance.
--
-- Both lineage references cascade: deleting either the source or the target
-- lineage removes the handoff and its summary reference. target_lineage_id is
-- NULL until the administrator confirms and the target lineage is created.
CREATE TABLE handoffs (
    id TEXT PRIMARY KEY,
    status TEXT NOT NULL CHECK (status IN (
        'requested', 'preflighting', 'stopping', 'summarizing',
        'summary_ready', 'target_creating', 'ready', 'failed', 'cancelled'
    )),
    failure_code TEXT NOT NULL DEFAULT '' CHECK (failure_code IN (
        '', 'preflight_failed', 'stop_failed', 'summarize_timeout',
        'summarize_invalid', 'target_unavailable', 'target_create_failed',
        'target_bind_failed'
    )),
    failure_message TEXT NOT NULL DEFAULT '',
    attempt INTEGER NOT NULL DEFAULT 0,
    source_lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id) ON DELETE CASCADE,
    source_agent TEXT NOT NULL DEFAULT '',
    source_device_id TEXT NOT NULL DEFAULT '',
    source_copy_id TEXT NOT NULL DEFAULT '',
    cut_id TEXT NOT NULL DEFAULT '',
    source_head TEXT NOT NULL DEFAULT '',
    source_adapter_version TEXT NOT NULL DEFAULT '',
    target_lineage_id TEXT REFERENCES protocol_lineages(lineage_id) ON DELETE CASCADE,
    target_agent TEXT NOT NULL DEFAULT '',
    target_device_id TEXT NOT NULL DEFAULT '',
    target_cwd TEXT NOT NULL DEFAULT '',
    summary_sha256 TEXT NOT NULL DEFAULT '',
    summary_bytes INTEGER NOT NULL DEFAULT 0,
    summary_tokens_estimated INTEGER NOT NULL DEFAULT 0,
    skill_version TEXT NOT NULL DEFAULT '',
    redaction_rule_version TEXT NOT NULL DEFAULT '',
    redaction_count INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    ready_at TEXT NOT NULL DEFAULT ''
);

-- One in-progress handoff per source lineage. failed, cancelled and ready are
-- terminal for this constraint: a retry that reactivates a failed record must
-- still lose to an active one.
CREATE UNIQUE INDEX handoffs_active_source ON handoffs(source_lineage_id)
    WHERE status IN ('requested', 'preflighting', 'stopping', 'summarizing',
                     'summary_ready', 'target_creating');
CREATE INDEX handoffs_source_created ON handoffs(source_lineage_id, created_at DESC);
CREATE INDEX handoffs_status ON handoffs(status);
