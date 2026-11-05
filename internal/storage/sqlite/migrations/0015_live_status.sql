CREATE TABLE protocol_live_status (
 lineage_id TEXT PRIMARY KEY,
 state_json TEXT NOT NULL,
 digest TEXT NOT NULL
);
