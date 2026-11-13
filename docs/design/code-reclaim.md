# Code restore reclamation

Runner code restores live under `runner/code-restore/<checkpoint>/attempts/attempt-*`. This page covers how they are inspected and retired, and why they are not yet moved or deleted.

## Preview

The default `code-reclaim` command is a read-only preview. Every reported attempt
has `disposition: protected` and a `ledgerHash` identifying the exact inspected
ledger. It does not archive or remove restore directories.
`reference-scan-incomplete-no-archive` explicitly means a complete negative proof
for Run receipts and native-home cwd references has not been established.

Use `agentrepo code-reclaim --data-dir DATA_DIR` to preview owned-layout attempts,
or add `--attempt ABSOLUTE_ATTEMPT_PATH` for one path. The command requires the
service data-directory lease: stop the Runner normally before inspecting its data
directory. It never stops a service itself. `--archive` and `--delete` are rejected during argument parsing; there is no purge option.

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

## Explicit retirement (`--retire`)

```sh
agentrepo code-reclaim --data-dir DATA --attempt ATTEMPT
agentrepo code-reclaim --data-dir DATA --retire --attempt ATTEMPT --expected-ledger-hash HASH
```

**The `--retire` request performs retirement only. It does not archive,
move, delete or free disk space.** Successful output is `retired-protected` with
`archive-not-performed-reference-scope-incomplete`. 
Only new ledger-v2 attempts can retire: code verification completed, a specific
native preparation stage failed before publication-intent, publication is absent,
and lineage/Run identities are recorded. Native data already present in the
managed home makes that failure ambiguous and leaves the attempt protected.
Legacy v1, in-progress, code-ok, publication-intent, native-ok, unknown, corrupt,
linked, dirty, untracked and ignored content remain protected.

Retirement takes the data-directory lock and attempt lock, rechecks the exact
ledger hash, state-file agreement and Git status under the attempt lock, then
reads every record in this DataDir's launches, runner/protocol-runs and runner/runs
registries. A matching Run/path, malformed record, unknown directory, linked root,
read error or oversized record blocks retirement. It does not use capped UI
terminal status as negative evidence. These scans are only additional blocking
checks, not complete negative-reference proof.

A durable ledger retirement tombstone is written before the state mirror. Native
publication checks the same attempt lock and terminal state; failed/retired
attempts cannot be reopened through publication or state progression. If a crash
lands between tombstone and state mirror, admission stays fenced, and a repeat
reports interrupted state publication instead of claiming success. It does not
repair or move anything automatically.

## Why no archive or move yet

The DataDir lock does not exclude independent Workers, other DataDirs, unmanaged
Agents, external native homes, user Git operations or Hub references. There is no
complete managed reference-registration boundary in this version. A free lock,
clean worktree or absent local receipt is not global proof of no references.
Published sessions retain native cwd references to the old worktree, including
Claude cwd-encoded project paths. Direct directory rename would also invalidate
Git's linked-worktree forward/back pointers and ledger absolute paths.

A future archive slice needs a closed declared management scope and durable
reference/tombstone admission gates covering every publication and run path.
Only then may an eligible never-published, never-run attempt use non-forced
`git worktree move` into same-volume managed trash, validate both Git pointers,
and advance a crash-recoverable move journal. Published and unknown attempts
remain excluded. Shared scratch repositories, hidden refs, CAS, native homes and
credentials are outside this retirement operation.
