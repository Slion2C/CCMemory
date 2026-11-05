-- Live projection and delta uploads. Heads are per copy and per kind, separate
-- from protocol_lineages.state_json, so they can never advance HistoryHead.
CREATE TABLE protocol_live_heads (
    lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id),
    copy_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('projection', 'delta')),
    state_json TEXT NOT NULL,
    PRIMARY KEY (lineage_id, copy_id, kind)
);
-- Accepted batches, keyed by batch ID. A replay must match the stored digest.
CREATE TABLE protocol_live_batches (
    lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id),
    kind TEXT NOT NULL CHECK (kind IN ('projection', 'delta')),
    batch_id TEXT NOT NULL,
    receipt_json TEXT NOT NULL,
    PRIMARY KEY (lineage_id, kind, batch_id)
);
-- One row per projected record or per delta. Seq gives a stable page order.
CREATE TABLE protocol_live_items (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    lineage_id TEXT NOT NULL REFERENCES protocol_lineages(lineage_id),
    kind TEXT NOT NULL CHECK (kind IN ('projection', 'delta')),
    copy_id TEXT NOT NULL,
    batch_id TEXT NOT NULL,
    search_text TEXT NOT NULL DEFAULT '',
    item_json TEXT NOT NULL
);
CREATE INDEX protocol_live_items_page_idx ON protocol_live_items(lineage_id, kind, seq);
