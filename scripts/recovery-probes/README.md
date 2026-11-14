# Native recovery probes

Bounded probes for the native recovery rules in `docs/design/native-recovery-evidence.md`.
Pinned: Claude Code 2.1.317, Codex CLI 0.164.0. Results are in
`docs/archive/m1.1/native-probe-matrix.md`. Sanitized run evidence is in `evidence/`.

## Files

- `lib.mjs`: bounded process runner (timeout, output cap, process-tree kill),
  a newline-delimited JSON-RPC client, redaction, hashing, JSONL parsing, the
  Claude cwd rewrite and history closure, and the Codex `history_base` prefix
  and chain walker (local structural checks, not native evidence).
- `codex-probe.mjs`: Codex native decoder matrix (app-server `thread/resume` and
  `thread/turns/list`, three repeats per case) plus a separate live new-turn check.
- `claude-probe.mjs`: Claude minimum-package matrix. Profiles `basic` (fixture
  companions) and `tooluse` (only files the real CLI wrote).
- `evidence/v2/`: current sanitized evidence.
- `evidence/v1-superseded/`: first-version evidence, kept for provenance. See its `SUPERSEDED.md`.
- Tests: `tests/recovery-probes/lib.test.mjs`.

## Usage

Tested on Node 24.18.0, Windows 10 Pro 10.0.19045. Other Node versions are not tested.

```sh
# Codex native decoder matrix. Needs no auth.
node scripts/recovery-probes/codex-probe.mjs --codex-bin "C:\Users\Administrator\AppData\Local\Programs\OpenAI\Codex\bin\codex.exe"

# Add the separate new-turn check. Runs only if `codex login status` reports a login.
node scripts/recovery-probes/codex-probe.mjs --live --codex-bin "<path>\codex.exe"

# Claude offline decoder matrix (fixtures, no model calls)
node scripts/recovery-probes/claude-probe.mjs

# Claude live: pinned binary, inherited login. Basic profile is about 10 small haiku calls, tooluse about 4.
node scripts/recovery-probes/claude-probe.mjs --live --profile both --claude-bin "<path>\claude.exe"

# Focused unit tests
node --test --test-reporter=spec tests/recovery-probes/lib.test.mjs
```

Options: `--out <dir>` sets the evidence directory (default: system temp).
`--timeout-ms <n>` sets the per-call timeout. `--keep` keeps the temp homes.
`--only <id,id>` (Claude) runs selected variants.

## Safety

- Every case and every variant gets its own temp home, and each Codex app-server
  gets its own `CODEX_HOME` and `CODEX_SQLITE_HOME`. Both are stripped from the
  inherited environment. A source home is never used as a target. Source trees
  are hashed (bytes and mtimes) before and after the variants.
- No shell is used for child processes. Stdin is closed. Each run has a timeout
  and an output cap, and the process tree is killed on timeout.
- Gates check exit code, timeout and truncation. A parsed field alone is not
  accepted.
- The scripts never read or copy `auth.json`, `.credentials.json`, keychain
  data, `config.toml` or user history. The login checks record only the verdict.
- Evidence is redacted. It contains hashes, sizes, exit codes, error codes,
  counts, type names and synthetic IDs. It does not contain prompts, model output,
  or item text.
- Claude's tool profile denies `Bash`, `PowerShell`, `WebFetch` and `WebSearch`.
  The first tool run used `PowerShell` even though `--allowedTools` did not list
  it. That run is kept as evidence (`claude-live-both-run1-tool-shell-not-denied.json`).

## Codex decoder rules

Per case, the native decoder runs three times in fresh homes and records every
outcome. The verdict is `native_unstable` if the repeats disagree. A case that
passes needs `thread/resume` to return the same thread ID, and `thread/turns/list`
to return every page. For chains and standalone files, the turn count must match
the fixture to be `native_verified_turns`. A chain that native accepts with fewer
turns is `native_accepted_partial_turns`.

The native turn list carries the physical rollout's own turns. Turns inherited
through `history_base` do not appear in it. The chain verdicts are therefore
partial, and the matrix doc says so.

## Claude new-turn rule

A run passes only if all of these hold:

1. `claude -p --resume <id>` exits 0 with no timeout, JSON `subtype` is `success`,
   `is_error` is false, and `session_id` equals the original.
2. The transcript at the expected target path grew.
3. The grown records contain a user record with the marker, followed by an
   `assistant` record for the same session with `message.stop_reason` set.

`grownPaths` lists every `<sessionId>.jsonl` under the target home that grew.

## Codex new-turn rule (live, login required)

Exit 0 with no timeout, a `thread.started` event whose `thread_id` matches
(parsed from JSON events, not string search), a user record with the marker, and a
`task_complete` record after it. The event field names are not verified against a
logged-in run, so the new-turn status stays unproven here.

## Offline verification report

`verification-report.mjs task|report` is a file contract and offline checker. It
starts no process, calls no model, checks no login, reads no credentials, and does
not change `RecoveryAuthorized` or production recovery permissions. Input is plain
JSON up to 256 KiB; output must be a new path. The deadline defaults to 10 minutes
(maximum 1 hour); errors print fixed diagnostic codes only.

- Bindings: `codeTreeOID` = `Manifest.TreeSHA` / `Checkpoint.Code.TreeSHA` (40 or
  64 hex), `nativeCutSHA256` = `NativeCut.Hash` (the record-chain hash, not a raw
  prefix SHA), `covers` = `CoversThrough`, `nativeSessionID` is the native ID, not
  the runtime ID. The code binding is required. Tasks are fixed at
  `adminAuthorized=false`, `productionAuthorized=false`.
- Observations have three levels (structure / process + decode / four-event new
  turn) and are all self-reported. Even a complete report yields
  `taskState=unproven` with blocker `trusted_executor_channel_missing`; Hub
  recovery readiness comes only from a signed attestation.
- The report exclusively creates `task.json.consumed`, flushes the full redacted
  report before writing output, and treats an interruption as consumed. This
  prevents local reuse, not tampering.

## Not covered

- Subagent transcripts and tool results written by the real CLI on other
  machines or with other prompts. The tool profile covers one run on one machine.
- Codex `archived_sessions` as a resume lookup. Native refuses archived threads.
- Codex compressed or non-JSONL references, `state_*.sqlite`,
  `session_index.jsonl`, `history.jsonl`, `config.toml` and `auth.json`.
  See `notGenerated` in the Codex evidence.
- macOS, Linux, and cross-device runs.
