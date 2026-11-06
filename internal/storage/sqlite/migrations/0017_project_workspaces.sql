-- Independent project/workspace registry, updated in protocol transactions.
CREATE TABLE project_workspace_catalog (
 id INTEGER PRIMARY KEY CHECK (id = 1),
 state_json TEXT NOT NULL
);
