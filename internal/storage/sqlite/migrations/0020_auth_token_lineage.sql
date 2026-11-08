-- Existing ars_ rows cannot be distinguished as browser versus access tokens.
-- Keep every audit row, but invalidate all legacy authentication credentials.
-- Device and Runner token tables are intentionally untouched.
ALTER TABLE auth_sessions ADD COLUMN kind TEXT NOT NULL DEFAULT 'legacy'
    CHECK (kind IN ('legacy', 'access', 'browser'));
ALTER TABLE auth_sessions ADD COLUMN parent_token_id TEXT
    REFERENCES auth_sessions(id) ON DELETE RESTRICT;

UPDATE auth_sessions
SET revoked_at = COALESCE(revoked_at, strftime('%Y-%m-%dT%H:%M:%f', 'now') || '000000Z')
WHERE kind = 'legacy';

CREATE INDEX auth_sessions_parent_token_idx ON auth_sessions(parent_token_id)
    WHERE parent_token_id IS NOT NULL;
CREATE INDEX auth_sessions_access_page_idx ON auth_sessions(kind, created_at DESC, id DESC);
