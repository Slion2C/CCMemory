---
name: test-agent-integration
description: Test an Agent's full-system integration in AgentRepo — catalogue conformance, adapter/state/handoff tests, real-CLI probes, and a real Hub + Runner run with terminal input, checkpoints and live reporting. Use when adding a new agent, verifying an agent integration, after fixing an Agent bug, or asked to run, launch or test an agent end to end.
---

# Test an Agent end to end

Paths are relative to the repo root. Work through the layers in order; only the
last one needs the real CLI and a browser.

The harness is [.claude/skills/test-agent-integration/driver.sh](.claude/skills/test-agent-integration/driver.sh).
It starts an isolated Hub on `127.0.0.1:17433` with its own data directories
outside the repo (`../agentrepo-skill-data/{hub,runner}`), pairs a Runner, and
prints the login URL. It never touches `work/hub` / `work/runner`. Override the
location with `DATA_ROOT=…`.

Prerequisites: Go (the repo's `go.mod`), Git (the fake-Agent suite checks it),
and `playwright-cli` for browser steps (verified with 0.1.13). Node.js is only
needed if you rebuild the frontend.

What "full-system" must prove, in one place:

| Claim | Proof |
|---|---|
| Agent is registered and complete | `TestDefaultAgentsConformance` sub-test |
| Native files parse and restore | `internal/agents/<agent>` + `statetest` |
| Runner detects the real CLI | `driver.sh status` → `"available":true` |
| Hub can launch it on a workspace | session reaches `running` |
| Terminal input reaches the PTY | web input accepted, Agent reacts |
| Native session is discovered/bound | `initializing → running`, `nativeKey` set |
| Checkpoint upload works (or fails closed) | `checkpointRequest` + `checkpoints` + runner log |
| Checkpoint restore works | stopped → start → running + history preserved |
| Live projection reports messages | `live-status` offsets + `live/projection` items |
| Delta reports after a baseline | runner log adopts checkpoint; `live/delta` items |
| Stop is confirmed | `running → stopped` with evidence |

## 1. Build

```bash
go build -trimpath -o bin/agentrepo.exe ./cmd/agentrepo   # Windows
go build -trimpath -o bin/agentrepo ./cmd/agentrepo       # Linux/macOS
```

The embedded UI is `web/dist`. Agent work never needs it rebuild; only frontend
changes require the Makefile's `web-build` target.

## 2. Catalogue conformance (seconds)

```bash
go test ./internal/agentcatalog -run 'TestDefaultAgentsConformance' -count=1 -v
```

This sub-tests every descriptor registered by `agentcatalog.DefaultAgents()`.
A new Agent must show up as its own `--- PASS` sub-test and satisfy:
`Transcript().Name()` / `State().Name()` / `State().CLI().Name` equal
`Name()`, `ResumeArgs(id)` contains the id, both handoff roles build from a
zero config, and `NativeHome` never escapes an isolated root. The
`internal/architecture` test in step 3 separately enforces
`TestAgentNamesStayInCatalogue` — no registry outside `internal/agentcatalog`.

If your Agent is missing from this list, the descriptor is not wired yet:
`internal/agentcatalog/<agent>.go` plus `internal/agents/<agent>/` and
`internal/handoffadapter/<agent>.go` (see ADR-0006 / the agy and pi entries).

## 3. Adapter, state engine and architecture (minutes)

```bash
go test ./internal/agents/<agent> -count=1
go test ./internal/agents/statetest -count=1
go test ./internal/architecture -count=1
```

`statetest` is the shared export → plan → stage → apply suite; it is the
quickest way to catch a broken manifest, digest or cwd rewrite. The
architecture test fails on forbidden imports or cycles, so run it after adding
files.

For Agents with a local mock server, the real-binary probe is gated by an env
var. Example (agy, mock Gemini, zero quota, ~8s):

```bash
AGENTREPO_REAL_AGY=1 go test ./internal/agents/agy -run TestRealAgyMockGeminiEndToEnd -count=1 -v
```

## 4. Full-system Hub + Runner (the real test)

Start the harness:

```bash
.claude/skills/test-agent-integration/driver.sh start
```

It builds `bin/agentrepo-skill[.exe]`, starts the Hub with
`AGENTREPO_ADMIN_PASSWORD=agentrepo-skill-pass`, creates a one-time pairing
token, starts a Runner, and waits for it to come online. Override with
`PORT=…`, `HUB_DATA_DIR=…`, `RUNNER_DATA_DIR=…`, `DEVICE_NAME=…`,
`AGENTREPO_ADMIN_PASSWORD=…`.

Check that the Runner sees your Agent:

```bash
.claude/skills/test-agent-integration/driver.sh status
```

The `agents` array in the devices JSON is the readiness probe result. Confirm
your Agent has `"available":true`, the expected version and an absolute path.
This is the first real end-to-end signal — if it is false here, stop and fix
the probe/CLI first.

Drive the UI (logs in and screenshots to `work/skill-state/hub.png`):

```bash
.claude/skills/test-agent-integration/driver.sh ui
```

Then, in that browser (or with `playwright-cli` directly):

1. 新建会话 → title + your Agent → select the online Runner → 启动.
2. Open 终端. The status must read `已连接 · 只读`, then `获取输入锁` →
   `已连接 · 网页输入已开启`.
3. Answer any first-run prompt of the Agent. agy, for example, asks
   `Do you trust the contents of this project?` — select with arrows and press
   `Enter`.
4. Send the Agent a first message. This is what creates its native session.
5. Verify the run leaves `initializing`:

   ```bash
   .claude/skills/test-agent-integration/driver.sh status
   ```

   `initializing → running`. If it stays `initializing`, the Runner's
   `DiscoverNew` cannot see a native session file yet — check the Agent's
   native home before blaming the Hub.
6. 保存检查点, 停止运行. Status must go `running → stopped`. For a text-based
   adapter the checkpoint appears in 历史 (step 5 has the pass criteria); an
   opaque adapter such as agy must fail closed with a clear error.

Stop the harness (data directories are kept):

```bash
.claude/skills/test-agent-integration/driver.sh stop
```

`driver.sh reset` stops and deletes the harness data. Use it after changing
pairing or when the Runner identity is stale.

## 5. Checkpoints and live reporting

Work against the harness from step 4. After `driver.sh start`, the admin
cookie is `work/skill-state/cookies.txt` and `driver.sh status` prints the
lineage ids.

### Live projection (always on)

Projection is history-only text uploaded by the Runner on a ~5 s debounce. It
never advances canonical history and never proves recoverability.

```bash
ID=<lineage id>
HUB=http://127.0.0.1:17433
curl -s -b work/skill-state/cookies.txt "$HUB/api/hub/protocol/lineages/$ID/live-status"
curl -s -b work/skill-state/cookies.txt "$HUB/api/hub/protocol/lineages/$ID/live/projection?limit=5"
```

Pass criteria:

- `live-status` reports a `projectionHead` with `records > 0`, and
  `projection.ackOffset` / `sourceOffset` advance as the Agent writes.
- `live/projection` items have `"authority":"history-only"` and carry
  user/assistant text (tool arguments stay out of the projection).
- UI 历史 → 实时投影 shows the same records.
- `live-status` `delta.pending` is `baseline-required` and `live/delta` is
  empty until a checkpoint exists. That is the expected default, not a bug.

### Delta (partial) after a baseline

Once a checkpoint is stored, the Runner adopts it and the log says
`实时增量从已验证的检查点建立基线`. Delta commits follow `--delta-interval`
(default 60 s) and only after new native records exist.

```bash
curl -s -b work/skill-state/cookies.txt "$HUB/api/hub/protocol/lineages/$ID/live/delta?limit=5"
```

Pass: `live/delta` items have `"authority":"partial"`, a
`baselineCheckpointId`, and a `fromOffset → toOffset` range. New native bytes
are required — an idle session never publishes a delta, and the ledger baseline
alone does **not** flip `live-status`; it can keep reporting
`delta.pending=baseline-required` until a delta is actually committed. Treat
`live/delta` as the authoritative view. Delta must not move the canonical head.

The automated counterpart runs the app's real LiveSync scheduler against a real
in-process Hub listener, SQLite and CAS, with a baseline checkpoint and an
injected lost ACK:

```bash
go test ./internal/app -run 'TestLiveSyncHTTPIntegration' -count=1 -v
```

This does not cover a real Agent's native resume; step 4 does.

### Checkpoint upload

In the UI: 保存检查点. By API (the exact route the UI uses):

```bash
curl -s -b work/skill-state/cookies.txt -X POST \
  -H 'Content-Type: application/json' -H "Origin: $HUB" \
  -d '{"action":"checkpoint","requestId":"ckpt-1"}' \
  "$HUB/api/hub/sessions/$ID/commands"
```

Poll the session state; `checkpointRequest.stage` progresses, then
`checkpoints` gains a checkpoint id (the format is implementation-defined:
`checkpoint-<run-id>` for migrated runs, hash-like ids for new captures) and
`restorable` becomes true. The Runner log records capture and upload. A
`FAILED` stage keeps `checkpointRequest.detail` and retries for up to two
minutes.

Stopping the run triggers a final checkpoint that covers the flushed tail.
Wait for it before expecting `restorable=true`: a manual checkpoint saved
mid-run can cover fewer records than the head that stop flushes.

Opaque native packages must fail closed: agy produces `package.tar`, so its
save ends `FAILED` with
`原生文件编码无法安全脱敏：package.tar` (ADR-0008 §6). Assert that clear
failure; do not treat it as a hang.

### Checkpoint restore

1. Stop the run and wait for `stopped` (stop also captures a final checkpoint;
   `checkpoint_lag` in the Runner log can delay the transition).
2. Select the session → 会话操作 → choose the Runner.
3. Pick **自动新建工作区** for tests. Never pick 原会话目录 when that checkout
   has uncommitted work — restore materializes the checkpoint's code there.
4. Click 在所选 Runner 启动. The Hub auto-selects the latest restorable
   checkpoint; there is no separate "restore" button.
5. Verify: a new run id, `state=running`, Hub history preserved, a workspace
   path under the Runner data dir, and the terminal shows the resumed
   conversation after any first-run wizard.
6. Stop the run again.

Inspect the auto-created workspace before trusting the code half: for a
session whose repository has no fetchable remote, restore can create an empty
directory and still resume the native conversation.

## 6. Fake-Agent protocol suite (claude/codex only)

```bash
go test -tags=runnerintegration -count=1 -timeout=15m ./internal/app -run '^TestRunnerIntegration$' -v
```

This builds the real Worker plus fake `claude`/`codex` binaries and covers
pairing, import, start/input/stop, resume, checkpoint boundaries, handoff and
hub outages across two Runners. `checkpoint_boundaries`,
`natural_exit_and_resume` and `former_owner_fork` are the checkpoint
upload/restore/fork regression cases. It is the regression net for the
execution Protocol — but it does **not** exercise a new Agent's CLI. Use the
harness in step 4 for that.

## Gotchas

- **An empty admin password is not "no login".** `passwordMatch` refuses an
  empty configured password, so a Hub started without
  `AGENTREPO_ADMIN_PASSWORD` can never be logged into and has no access token
  yet. Always set one; the driver does.
- **Admin mutations need an `Origin` header.** Without
  `Origin: http://127.0.0.1:<port>` the Hub answers `请求来源不匹配`.
  `driver.sh`'s `api_post` adds it.
- **Hub and Runner need different data directories.** Both take the data
  lock (`internal/platform/datalock`).
- **Keep the Runner data directory outside this Git worktree.** A workspace
  under `work/...` is still a subdirectory of the repo. Its code checkpoint is
  rooted at the repo top, and a later restore fails with
  `GetFileAttributesEx ...\<workspace>: The system cannot find the file
  specified`. The driver defaults to `../agentrepo-skill-data`; keep it there.
- **Windows locks the running `.exe`.** Rebuilding `bin/agentrepo.exe` fails
  while your local Hub/Runner runs from it; the driver builds a separate
  `bin/agentrepo-skill.exe`.
- **Git Bash's `$!` is not the Windows PID** after `( exec native.exe ) &`.
  The driver finds processes by command-line marker (`--port` / `--hub-url`)
  and stops them with `taskkill`.
- **The web terminal is read-only by default.** Nothing reaches the PTY until
  `获取输入锁` is enabled, so a session can appear frozen while it is really
  waiting for a keypress.
- **First-run state belongs to the Agent.** agy prompts for workspace trust,
  persists the accepted path into
  `~/.gemini/antigravity-cli/settings.json` → `trustedWorkspaces` (one new
  entry per Hub workspace), and creates `conversations/<uuid>.db` only after
  the first user message. Claude in a fresh Runner home opens its text-style
  onboarding. Answer these in the terminal; the launcher adds no bypass flag.
- **`available:true` does not prove credentials.** Isolated-home Agents start
  with a fresh home. Pi's capability reported available (binary and version
  probe), yet its first turn failed with
  `401 … authentication_error … invalid x-api-key` because the isolated
  `auth.json` was empty. Configure credentials in the Runner home (or test a
  device-wide Agent) before asserting model turns; readiness probes live in
  the adapter and are not all surfaced in device capabilities.
- **Opaque native packages cannot be checkpointed.** Checkpoint capture
  requires text redaction, so an `OpaquePackageAdapter` such as agy
  (`package.tar`) fails closed with `原生文件编码无法安全脱敏`. That is the
  expected state until opaque checkpointing exists; assert the explicit
  failure.
- **Live delta starts without a baseline.** Until a checkpoint exists,
  `live-status` says `delta.pending=baseline-required` and `live/delta` is
  empty. Projection still works; don't report this as a broken feed.
- **`live-status` can lag `live/delta`.** The Runner reports diagnostics on a
  separate interval; a repeated `live diagnostic report retry pending …
  protocol_conflict` in its log leaves `live-status` stale while committed
  delta items are already readable from `live/delta`.
- **Stop captures a final checkpoint.** A `checkpoint_lag` line in the Runner
  log can keep the run in `stopping` while history is reconciled.
- **An auto-created restore workspace can be empty.** If the session's
  repository has no fetchable remote, code restore may materialize nothing
  while the native conversation resumes. Check the files, not just
  `state=running`.
- **`codex` availability depends on the install.** A `.js` entry point needs
  `node`; the same machine can report `available:false` on one Runner version
  and `true` on another. Read the device capabilities, don't assume.
- **The Playwright MCP server may fail to connect.** The `playwright-cli`
  command works (`playwright-cli --version` → 0.1.13). Sessions are named with
  `-s=<name>`.

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `请求来源不匹配` on a curl POST | Add `-H "Origin: http://127.0.0.1:<port>"`. |
| `远程终端尚未连接，请稍后重试` (409) | The Runner relay is not registered yet. Click 重连 after the run reaches running; the UI does not auto-retry. |
| Terminal shows `连接失败：终端可能尚未就绪或已退出` | The first WebSocket attempt raced the relay. Click 重连 or refresh the page. |
| Run stuck in `initializing` | Agent-specific first-run prompt (trust/login) or no native session file yet. Inspect the terminal and the Agent's native home. |
| Runner never comes online | `work/skill-state/runner.log`; pairing tokens are one-time — `driver.sh reset` and start again. |
| `The process cannot access the file ... bin/agentrepo.exe` | A running instance locks the binary; use the driver's dedicated binary or stop the instance. |
| `driver.sh stop` reports stopped but the port still answers | Old driver builds used wrapper PIDs. Current version matches command lines; verify with `tasklist` / `Get-CimInstance Win32_Process`. |
| UI opens but every API is 401 | The Hub process was started with a different password than the one you typed. Restart the harness. |
