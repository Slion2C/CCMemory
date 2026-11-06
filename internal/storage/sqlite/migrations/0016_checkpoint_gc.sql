-- Explicit offline GC resumes unfinished file removals after a crash.
CREATE TABLE IF NOT EXISTS checkpoint_gc_queue (sha256 TEXT PRIMARY KEY);
