CREATE TABLE executions (session_key TEXT PRIMARY KEY, state_json TEXT NOT NULL);
CREATE TABLE execution_bindings (
 device_id TEXT NOT NULL,
 native_key TEXT NOT NULL,
 session_key TEXT NOT NULL REFERENCES executions(session_key),
 PRIMARY KEY(device_id,native_key)
);
CREATE TABLE execution_ids (
 kind TEXT NOT NULL,
 id TEXT NOT NULL,
 session_key TEXT NOT NULL REFERENCES executions(session_key),
 PRIMARY KEY(kind,id)
);
