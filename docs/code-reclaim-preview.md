# Code restore reclamation preview

This phase is inspection and publication fencing only. It does not archive or
remove restore directories. Every reported attempt has `disposition: protected`.
`reference-scan-incomplete-no-archive` explicitly means a complete negative proof
for Run receipts and native-home cwd references has not been established.

Use `agentrepo code-reclaim --data-dir DATA_DIR` to preview owned-layout attempts,
or add `--attempt ABSOLUTE_ATTEMPT_PATH` for one path. The command requires the
service data-directory lease: stop the Runner normally before inspecting its data
directory. It never stops a service itself. `--archive` and `--delete` are absent.

New restores persist a versioned `attempt.json` before restoring code. The ledger
records the canonical data directory, attempt directory, worktree, checkpoint and
state. An attempt-local exclusive lock protects restore and publication changes;
the offline CLI also holds the outer data-directory lease. Native publication is
preceded by durable `publication-intent` with Agent, home, native ID and cwd. A
crash after native writes and before `native-ok` therefore retains the cwd
reference. The ledger is an ownership marker, not a cryptographic signature.

Historical attempts without a recognized ledger remain protected. All states,
including `in-progress`, `code-ok`, `native-ok`, future/unknown states and
`publication-intent`, remain protected without age-based inference. Preview
rejects path escape and symlink/irregular path components, reports held or unknown
restore locks, and diagnoses real Git changes, untracked/ignored files and extra
attempt-directory entries. Repeated preview does not move or delete worktrees.
An existing lock file is never interpreted as a live holder solely by existence.

Future archival requires a separately approved operation, a complete reference
scan and an explicit eligibility state/proof; it must recheck under the same
exclusion boundary and move only eligible owned attempts to same-filesystem
trash. Final deletion is another step. User or historical directories are never
automatically collected. A clean Git worktree alone is not eligibility evidence.
