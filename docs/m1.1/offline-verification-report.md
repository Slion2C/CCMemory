# Offline resume diagnostic report

This slice is a file contract and offline validator, **not trusted resume proof**.
It does not change `RecoveryAuthorized`, checkpoint validation, or production
recovery permissions. It starts no child process, calls no model, checks no login,
and reads no credential files or credential environment variables. Existing live
probe scripts are not invoked. Real Agent execution requires separate approval.

## Commands

```sh
node scripts/recovery-probes/verification-report.mjs task --input input.json --out task.json
node scripts/recovery-probes/verification-report.mjs report --task task.json --observation observation.json --out report.json
```

All inputs are regular JSON files capped at 256 KiB. Output paths must be new;
files are created with private permissions where the platform supports them.
The task deadline defaults to ten minutes, with a one-hour maximum. Errors print
fixed diagnostic codes rather than paths, parser text or input content.

The task input contains `assignedVerifier`, `targetRuntime` (deviceId, runtimeId,
machineId, generation), optional `ttlSeconds`, and `binding`. The exact binding
fields are:

- `agent` (`claude` or `codex`), `agentVersion`, `agentBinarySHA256`, `nativeSessionID`.
- `manifestSHA256`, `nativeCutSHA256`, `nativeCutOffset`.
- `covers`: hash, offset, records; `expectedTurns`.
- `codeManifestSHA256`, `codeBundleSHA256`, `codeTreeOID`, `codeObjectFormat`, `rulesVersion`.

SHA256 fields must be lowercase 64-digit hex. `codeTreeOID` maps directly to
`codecheckpoint.Manifest.TreeSHA` / `Checkpoint.Code.TreeSHA`: 40 lowercase hex
for `codeObjectFormat=sha1`, or 64 for `sha256`. Code binding is required, not
optional, for this contract. `nativeCutSHA256` is `NativeCut.Hash` (the native
record chain hash at the cut), not the SHA256 of raw prefix bytes;
`nativeCutOffset` maps to `NativeCut.Offset`. `covers` maps to `CoversThrough`'s
chain hash, offset and record count. `nativeSessionID` is the native session ID
from the native package, never a runtime ID. The canonical JSON package hash
covers every binding field. The task adds a random ID,
256-bit nonce, creation/deadline times and explicit `source=offline-local`,
`adminAuthorized=false`, `productionAuthorized=false`. It is not a Hub admin task.

## Observation contract

An observation echoes taskId, nonce, packageHash, the exact binding,
`verifierId=assignedVerifier`, and the exact targetRuntime. Those comparisons
catch diagnostic mixups; verifierId is self-reported, not authenticated.
Although nativeSessionID participates in exact package binding, sessionMatched
is still a caller assertion. No native transcript is inspected here, so this
validator does not prove that the Agent resumed that same native session.

Separate reported evidence levels are evaluated:

1. `structural.complete=true` is only a structural observation.
2. `process` must report exitCode 0, timedOut false, truncated false and
   spawnError false. `decoder` must report sessionMatched true, allPages true,
   and turns exactly equal to expectedTurns.
3. `transcriptGrew=true` plus exactly four ordered `events` are required for a
   new-turn observation: marker-user, completed-assistant, followup-user,
   completed-assistant. Each echoes nonce and sessionMatched true; assistant
   events also set completed true.

The followup is an additional diagnostic contract, stricter than the old probe's
single-marker check. It does not trigger either turn or any paid call. All
process, transcript and decoder fields are reported assertions. This validator
neither enforces process bounds nor proves that a native Agent actually ran.
Missing, partial, timed-out or truncated observations stay unproven.

Even a complete synthetic observation produces `taskState=unproven`,
`trust=unproven`, `productionAuthorized=false`, and blocker
`trusted_executor_channel_missing`. Individual observation fields may be passed;
that label never authorizes production recovery. Reports emit only fixed enums,
hashes, counts and times, never prompts, model outputs or arbitrary error text.

## Local consume bookkeeping

Report generation exclusively creates `task.json.consumed`. Concurrent callers
cannot both claim that path. The ledger stores and flushes the complete sanitized
report before the separate output is created. If output creation fails, the
ledger's report remains available and a retry does not emit a second report.
An interrupted ledger write is conservatively consumed and requires a new task.
This is local prevention of accidental reuse, not tamper-resistant replay
protection: a user who edits or deletes these files can bypass it. There is no
trusted executor identity, signed result, secure ledger, or Hub acceptance path.
