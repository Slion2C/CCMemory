# Native probe matrix (Claude Code 2.1.317, Codex CLI 0.164.0)

Scope: the native recovery facts from `docs/design/native-recovery-evidence.md`. Each row
states what was observed on one machine. Nothing here covers other versions,
other operating systems, or real long-running sessions.

This document replaces the first matrix. The first matrix is kept under
`scripts/recovery-probes/evidence/v1-superseded/` with its `SUPERSEDED.md`.
Corrections are listed in the last section.

## Environment

| Item | Value |
| --- | --- |
| OS | Windows 10 Pro 10.0.19045, x64 |
| Claude Code | 2.1.317, native `claude.exe` from a temp npm prefix, sha256 `26b01ec22df2c17ac7f5703aa547d36706e8d58412136ced0344a8ced4d86038`. The global 2.1.318 install was not changed. |
| Codex CLI | `codex-cli 0.164.0`, `codex.exe` at `C:\Users\Administrator\AppData\Local\Programs\OpenAI\Codex\bin\`, sha256 `6f267830b029ee25d9339864aa867cd45de9f8fd4c5ea007d2e63c13a0c66d36` |
| Claude auth | A clean `CLAUDE_CONFIG_DIR` reports `loggedIn: true`, method `oauth_token`, from the inherited environment. No credential file was read or copied. |
| Codex auth | A clean `CODEX_HOME` reports `Not logged in` and exits 1. No API key variable is set. New turns are `blocked_auth`. The native decoder does not need auth. |

Current evidence (sanitized) is in `scripts/recovery-probes/evidence/v2/`:

| File | Contents |
| --- | --- |
| `claude-offline-matrix-v2.json` | Claude basic decoder matrix, no model calls |
| `claude-live-basic-tooluse-v2-final.json` | Claude live, basic and tooluse profiles, final code |
| `claude-live-tooluse-run2-shell-denied.json` | Claude tooluse rerun with shell and web tools denied |
| `claude-live-both-run1-tool-shell-not-denied.json` | Earlier run; the tool run used PowerShell. Kept for provenance |
| `codex-native-live-gate-v2-final.json` | Codex native matrix, three repeats per case, login gate, final code |
| `codex-native-v2-prerepeat-run.json`, `codex-native-v2-stability-run1.json`, `codex-native-v2-stability-run2.json` | Earlier Codex runs with a single decode per case. The off-by-one case differs between them |

## Claude Code 2.1.317: minimum package matrix

### Basic profile (main transcript from the CLI, companions are fixtures)

The real CLI wrote the main transcript (`claude -p --session-id`, model `haiku`)
in a source home with cwd `Source Work.v1`. The companion files, file-history,
session-env, shell snapshots, the unrelated project, and `history.jsonl` are
fixtures written by the probe. They are labelled `fixture` in the evidence and
are not CLI output. The source tree (bytes and mtimes) was the same before and
after the variants.

Each variant is a new home with cwd `Target Work.v2`. Its main transcript has its
top-level `cwd` rewritten to that cwd. Each variant ran `claude -p --resume <id>`,
which the CLI answered in a separate process.

| Variant | Withheld | Readable | History closed | Native resume | New turn | Outcome |
| --- | --- | --- | --- | --- | --- | --- |
| full | none (control) | yes | yes | passed | passed | verified |
| main-only | every group except main | yes | yes | passed | passed | verified |
| omit-companion | fixture subagents and tool-results | yes | yes | passed | passed | verified |
| omit-file-history | fixture file-history | yes | yes | passed | passed | verified |
| omit-session-env | fixture session-env | yes | yes | passed | passed | verified |
| omit-shell-snapshots | fixture shell-snapshots | yes | yes | passed | passed | verified |
| omit-unrelated-project | fixture other project | yes | yes | passed | passed | verified |
| omit-home-history | fixture history.jsonl | yes | yes | passed | passed | verified |
| omit-main | main transcript | no | no | **failed, exit 1** | failed | native fails without main |
| wrong-project-dir | main placed under the source cwd encoding (target cwd differs) | yes | yes | passed | **failed** | resumed, but appended to the source-encoded path |

What the basic profile shows:

- For this synthetic session, the fixture groups made no difference to resume or
  a new turn. This does not show they are unneeded. Real subagent, tool-result or
  file-edit state was not produced by the CLI in this profile. It was only in
  the tooluse profile.
- Without the main transcript, the CLI exits 1. That is the native result for
  this session. The earlier claim that main is required came from our readable check.
  The native decode was not attempted then.
- `wrong-project-dir`: the CLI resumed by session ID and appended to
  `projects/<source-encoding>/<id>.jsonl` inside the target `CLAUDE_CONFIG_DIR`.
  The expected target path did not grow, so the strict new-turn rule fails. The
  CLI does not seem to enforce the cwd encoding for `--resume` inside a config
  dir. Packaging should still place files at the target encoding.

### Tooluse profile (only files the CLI wrote; no fixtures)

The real CLI ran a prompt that uses Write, Read, and a subagent (Agent tool), with
`--permission-mode acceptEdits` and `--disallowedTools=Bash,PowerShell,WebFetch,WebSearch`.
Tool evidence in the final run: `Write` ×2, `Read` ×1, `Agent` ×1, 4 tool
results, `subtype: success`, `is_error: false`, session ID matched.

Real groups in that run:

| Group | Provenance | Files |
| --- | --- | --- |
| main | real_cli | 1 |
| companion | real_cli | 2: `subagents/agent-*.jsonl` and `subagents/agent-*.meta.json` |
| file-history | not_generated | 0 |
| session-env | not_generated | 0 |
| shell-snapshots | not_generated | 0 |
| unrelated-project | not_generated | 0 (never generated by this profile) |
| history.jsonl | not_generated | 0 |

Variants with real files:

| Variant | Readable | Native resume | New turn | Outcome |
| --- | --- | --- | --- | --- |
| tool-full | yes | passed | passed | verified |
| tool-main-only | yes | passed | passed | verified |
| tool-omit-companion (real subagent files) | yes | passed | passed | verified |

Groups marked `not_generated` have no variant. They are not claimed as needed or
unneeded. The tool run shows that the real subagent companion is written, and
that a resume succeeds with that companion removed, in one run.

### Claude claims, stated narrowly

- Main transcript only (basic profile, one run on one machine): native resume and
  a new turn passed for a synthetic session that the real CLI wrote.
- Without the main transcript: native resume exits 1.
- Real subagent companion files (tooluse profile, one run): resume and a new turn
  passed with them removed.
- Not established: file-history, session-env, shell snapshots and home-level
  history, because the CLI did not write them in the tool run. Companion results
  for the basic profile describe fixtures only.

## Codex CLI 0.164.0: native decoder matrix

Method: each case is a set of rollout files in a fresh `CODEX_HOME` with a fresh
`CODEX_SQLITE_HOME`, served by `codex app-server --listen stdio://`. The probe
sends `initialize`, `initialized`, `thread/resume` (by stable session ID), and
`thread/turns/list` with `itemsView: "full"`, following cursors up to 10 pages.
No turn is started and no auth is used.

Fixtures are paginated rollouts with envelope `ordinal`, `history_mode: "paginated"`
on session_meta, and `history_base` on child files. Each case ran three times in
fresh homes. The verdicts below come from the final run (`codex-native-live-gate-v2-final.json`).
All repeats agreed in that run.

| Case | Native | Turns | Verdict | Expected |
| --- | --- | --- | --- | --- |
| standalone-legacy | resume ok | 1 (2 items) | native_verified_turns | accepted |
| standalone-paginated | resume ok | 1 (0 items) | native_verified_turns | accepted; items not decoded |
| archived-placement | `-32600`, "session is archived. Run `codex unarchive`" | none | native_rejected_unexpected | native refuses archived threads |
| chain-two-files-exact | resume ok | 1 | native_accepted_partial_turns | 2 logical turns |
| chain-three-levels | resume ok | 1 | native_accepted_partial_turns | 3 logical turns |
| chain-parent-with-tail | resume ok | 1 | native_accepted_partial_turns | 2 logical turns |
| negative-offset-off-by-one | `-32600`, "cutoff byte offset is past the source rollout" | none | native_rejected (3/3 in final run) | rejected |
| negative-ordinal-mismatch | resume ok | 1 | native_accepted_unexpected (3/3) | rejected |
| negative-ordinal-gap | resume ok | 1 | native_accepted_unexpected (3/3) | rejected |
| negative-history-mode-legacy | resume ok | 1 | native_accepted_unexpected (3/3) | rejected |
| negative-missing-base | `-32600`, "missing source rollout" | none | native_rejected | rejected |
| negative-cycle | `-32600`, "cycle detected" | none | native_rejected | rejected |
| negative-invalid-jsonl | turns list empty (0 turns) | 0 | native_rejected | rejected |
| negative-empty-main | `-32600`, "no rollout found for thread id" | none | native_rejected | rejected |
| negative-no-session-meta | `-32600`, "no rollout found for thread id" | none | native_rejected | rejected |

### Points the native results make

- Native rejects the bad base offset, a missing base, a cycle, an empty main
  file and a main file without session_meta. It also rejects the archived
  placement, so `archived_sessions/` is not a resume lookup.
- Native accepts three inputs our local checker rejects: an ordinal mismatch
  between `end_ordinal_exclusive` and the byte offset, an ordinal gap in the
  parent, and a `history_base` in a file that has no paginated `history_mode`.
  Our local checks stay in place, because native acceptance does not show the
  inputs are correct.
- Chains: native resumes the chain, but `thread/turns/list` returns only the
  physical rollout's own turn. Inherited turns do not appear. The chain verdict
  is therefore `partial` (see the method notes above). This does not prove
  the chain history is restored.
- Paginated fixtures: native returns turns with status `completed`, but no
  items for paginated records. Item-level decoding is unproven for paginated
  rollouts.
- Variance: the off-by-one case was accepted in two of the five single-decode
  runs and rejected in the others. The three-repeat final run rejected it 3 of 3.
  The cause is not known. Native verdicts are therefore reported per repeat
  (`acceptedVotes`) rather than as a single boolean.

### Codex local structural checks (our parser, not native)

`local` in the evidence is our own parser. It disagrees with native on the three
accepted negative cases above (local rejects, native accepts). It also accepts
the chains, which native also accepts but only partly. Local results are not
evidence of native restoration.

### Codex live new turn

`codex login status` reports not logged in (exit 1). The new-turn check returns
`blocked_auth`. No `codex exec resume` was run. The parser for `thread.started`
and `task_complete` events is written, but the field names are not verified
against a logged-in run.

### Not generated or excluded

| Item | Status |
| --- | --- |
| Compressed or non-JSONL reference (`.zst`) | unsupported (ADR-0002); not generated |
| `state_*.sqlite`, `session_index.jsonl`, `history.jsonl` | excluded from the package by design; not generated. `CODEX_SQLITE_HOME` is isolated per case |
| `config.toml`, `auth.json` | target-local; never copied or read |

## Corrections to the first matrix

- The first Codex matrix called local parse results "chain_verified". Those were
  our parser only and are not native evidence. Native results are now separate.
- The first Codex negative cycle failed for an invalid offset, not for a cycle.
  The cycle fixture now fails with reason `cycle`.
- The first Codex login gate treated the non-zero exit of `codex login status`
  as a failed check. The CLI exits 1 for "Not logged in". The gate now reads the
  verdict and checks timeouts, spawn errors and truncation.
- The first Claude basic matrix skipped the native attempt for `omit-main`. It is
  now run. The CLI fails with exit 1.
- The first matrix described the Claude companion, file-history, session-env,
  shell and home groups as fixture-only. The tooluse profile now has real
  companion files for one run. The other groups were not generated by the CLI.
- The first Codex decoder checked our own parser only. The current decoder uses
  the native app-server.

## Reproduce

```sh
node --test --test-reporter=spec tests/recovery-probes/lib.test.mjs
node scripts/recovery-probes/codex-probe.mjs --codex-bin "C:\Users\Administrator\AppData\Local\Programs\OpenAI\Codex\bin\codex.exe"
node scripts/recovery-probes/codex-probe.mjs --live --codex-bin "C:\Users\Administrator\AppData\Local\Programs\OpenAI\Codex\bin\codex.exe"
node scripts/recovery-probes/claude-probe.mjs
node scripts/recovery-probes/claude-probe.mjs --live --profile both --claude-bin "<path>\claude.exe"
```

The live Claude run makes about 15 `haiku` calls (basic 11, tooluse 4). Use `--only` to run a subset.

## Limitations

- One Windows machine. No Linux, macOS, or cross-device run.
- Claude: one main-transcript session and one tool-use session. The tool profile
  used one prompt. Other companion types may appear in other sessions.
- Codex: native decode only. No logged-in resume or new turn. Chain completeness
  is not proven. Paginated item decoding is not proven.
- Codex: the native decoder varies between runs for at least one case. The reason
  is not known. Three repeats are a sample, not a guarantee.
- Nothing here changes an Agent's recoverability status. The probes support the
  limits above, not a `recoverable=verified` claim.
