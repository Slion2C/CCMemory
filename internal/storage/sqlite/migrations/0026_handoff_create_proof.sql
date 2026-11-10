-- Target creation proof (#81). A target_create_failed handoff may only be
-- retried when the target device can prove the outcome:
--   not_started   no process or thread was started; a retry may create again
--   thread_exists a native thread exists; a retry must bind the same thread
--   unknown       no proof; the handoff stays locked
-- The empty value covers records written before this column existed and is
-- read as unknown by retry planning.
ALTER TABLE handoffs ADD COLUMN target_create_proof TEXT NOT NULL DEFAULT ''
    CHECK (target_create_proof IN ('', 'not_started', 'thread_exists', 'unknown'));
