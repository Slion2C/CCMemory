-- Structured approval prompts relayed from a Runner to an authenticated phone.
-- Additive only: no existing row is read or rewritten. The detail column keeps the
-- bounded prompt text the Agent produced; the Hub never derives it.
--
-- decision/decided_by/decided_at record exactly one human answer. confirmed_at is
-- set only after the owning Runner reports that the Agent consumed that answer.
CREATE TABLE execution_approvals (
    approval_id TEXT PRIMARY KEY,
    session_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    device_id TEXT NOT NULL,
    runtime_id TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision >= 1),
    digest TEXT NOT NULL CHECK (length(digest) = 64),
    state TEXT NOT NULL,
    decision TEXT NOT NULL DEFAULT '',
    decided_by TEXT NOT NULL DEFAULT '',
    decided_at TEXT,
    confirmed_at TEXT,
    error_code TEXT NOT NULL DEFAULT '',
    expires_at TEXT NOT NULL,
    state_json TEXT NOT NULL
);

CREATE INDEX execution_approvals_session ON execution_approvals(session_key, state);
CREATE INDEX execution_approvals_expiry ON execution_approvals(expires_at);
