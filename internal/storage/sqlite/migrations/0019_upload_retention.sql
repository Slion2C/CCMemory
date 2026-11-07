-- Upload retention: owner-scoped pending-upload counts and byte sums used by the
-- admission quota check. Forward-only: never edit this file after it ships.

CREATE INDEX blob_uploads_owner_expiry_idx ON blob_uploads(owner_device_id, expires_at);
