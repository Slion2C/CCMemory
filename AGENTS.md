# AgentRepo

Repository-centric manager for Codex / Claude Code sessions across devices: one Go binary (module `agentrepo`) with an embedded Vite/React frontend. M1.0 local session management runs; Hub/Runner, the content store and the native-state engine exist, but cross-machine handoff is not fully verified. For package ownership or runtime file paths, read `docs/directory-structure.md`. Product docs (Chinese): `PRODUCT.md`, `DESIGN.md`, `docs/requirements.md`, `docs/milestones.md`, `docs/architecture.md` (target design, partly unimplemented), `docs/design/` (current feature design; index in `docs/design/README.md`), `docs/adr/`. `docs/archive/` holds superseded process records; do not treat it as current rules.

## Architecture

### Process modes

`cmd/agentrepo` parses `local` (default), `hub`, `runner` and `verify`, plus the maintenance commands `runner-stop`, `code-reclaim`, `baseline-tasks`, `backup`, `restore` and `migrate`; `internal/app/mode.go` wires each mode.

- **local**: scans native Codex/Claude homes, persists a session snapshot, serves HTTP API, WebSocket terminal and UI.
- **hub**: multi-device server with admin password, device pairing, `PublicOrigins`, and a CAS under `<data-dir>/hub/` (`agentrepo.db`, `objects/<sha256[:2]>/<sha256>`).
- **runner**: connects to a hub with a one-time `arp_` code or a saved device token.
- **verify**: checks a stopped hub's SQLite references against its CAS files.

`local`, `hub` and `verify` take the data-directory lock (`internal/platform/datalock`) before opening SQLite and close the database before releasing the lock. `runner` also holds that lock, stores its identity in `runner/device.json` and protocol stop evidence and receipts in `runner/protocol-runs/` (`runner/runs/` is the legacy executor path), and opens no SQLite database.

For execution ownership, leases, stop evidence and restart fencing, read `docs/design/execution-protocol.md` and `docs/design/lineage-protocol.md`; for same-Agent relay, `docs/design/same-agent-handoff.md`.

Hidden entry `agentrepo __terminal <launch-spec>` (`internal/terminal/worker`): one worker per launch drives one PTY and one Agent process, holds the session lock, and logs to `<data-dir>/logs/<id>.log`. The browser terminal, and the optional `--native-terminal` console, share that PTY. Closing the browser does not stop the Agent. Platform code lives in `*_windows.go` / `*_other.go` pairs.

### Package layers

`internal/architecture/tests_test.go` fails on forbidden imports and cycles across all build tags. Check it before adding an import.

Target module boundaries (capability modules + read models) are recorded in `docs/module-architecture.md`; the completed five-slice composition-root migration is archived in `docs/archive/app-orchestration.md`. The architecture test enforces the current tree; new module rules are added as each phase lands.

- **Core** (`sessions`, `auth`, `devices`, `content`, `agentstate`, `terminal`, `runner`, `handoff`, `handoffhub`): business logic and interfaces (e.g. `sessions.TranscriptAdapter`). Must not import `app`, `transport/*`, `storage/*`, `terminal/worker`, `agents/*` (except `agents/command`), `database/sql`, `net/http`, websocket or sqlite.
- **Orchestration** (`runnerengine`, `checkpointengine`, `handoffengine`): device-side workflows that may span core, agents, storage and transport. Only `app` may import them, and they never import each other. See `docs/module-architecture.md`.
- **Agent handoff adapter** (`handoffadapter`): the shared summary and target-creation pipelines plus the per-Agent native seam. Only `app` may import it; it may import `handoffengine` and `agents/*`, but never storage, transport or a sibling engine. See ADR-0006.
- **Agent catalogue** (`agentcatalog`): the single source of Agent identity, display name, default home/env, binaries, transcript/state adapters, probe facts and handoff factories. Only `app` and `cmd/agentrepo` may import it; engines receive narrow ports instead. Adding an Agent means one descriptor file. It also owns the executable descriptor (`command.CLI`), writer-lock preflight and recovery-package rules, and `TestAgentNamesStayInCatalogue` enforces this boundary.
- **Capability modules** (`kernel`, `access`, `catalog`, `execution`, `workspace`): kernel holds shared value types and imports nothing; access owns repository/project/session authorization; catalog owns directory/history/attribute use cases; execution owns the legacy handoff state machine and its read projection; workspace owns project/workspace values and pure rules. `sessions` keeps compatibility aliases and repository identity rules.
- **Agents** (`internal/agents/{claude,codex,opencode,agy,pi,grok}`): native formats, layout, state export, cwd rewriting (`opencode` stores no files; `agy` uses an opaque package). `internal/agentcatalog` supplies the explicit adapter instances and is the only Agent registry; there is no global mutable registry.
- **Storage** (`storage/{sqlite,sessionfs,contentfs,gitmeta}`): must not import transport or agents.
- Repository identity and alias rules live in `sessions`; `storage/gitmeta` performs read-only Git probes. `app` injects the probe into local and Runner scans.
- **Transport** (`transport/httpapi`, `transport/hubclient`): gets capabilities from `app`, never opens stores.
- **Protocol** / **platform**: wire types and low-level helpers only.
- **`internal/app`**: the only composition root. **`internal/testsupport`**: test-only.
- Legacy package names (`service`, `repository`, `handler`, `mode`, `model`, `adapters`) are rejected under `internal/`.

### Native state engine

`internal/agentstate` exports/restores native session files as a manifest plus CAS objects (export → plan → stage → apply). Restores rewrite only cwd fields (plus Codex `history_base` offsets) and keep all other bytes. Codex chains write base files to `archived_sessions/` first and the main rollout to `sessions/` last. Formats and blocking rules: ADR-0001 (Claude), ADR-0002 (Codex).

### Frontend

`web/src`: React 19 + TypeScript + xterm.js + Lucide. `api.ts` is the HTTP client, `protocol.ts` mirrors `internal/protocol/terminal`, `LiveTerminal.tsx` owns the WebSocket PTY view (read-only until input is enabled). Follow `DESIGN.md` for UI.

## Bug-fix verification

- After fixing a bug, run the frontend Playwright end-to-end tests (`make e2e`, or `cd web && npx playwright test`) before reporting completion. If `web/src` was modified, rebuild `web/dist` (`make web-build`) first when running against the embedded Go binary.
- For Agent-related bugs (native transcript or state, launch/terminal, native-session discovery, checkpoints, live projection/delta, handoff), use the `test-agent-integration` skill (`.claude/skills/test-agent-integration/SKILL.md`) after fixing each bug point, before moving to the next one. At minimum run catalogue conformance plus the adapter/state tests; run the real Hub + Runner harness (`driver.sh start`, `status`, `stop`) whenever the fix touches launch, terminal input, discovery binding, checkpoint upload/restore or live reporting. Unit tests alone do not prove an Agent fix.
- Continue investigating, fixing, and re-running E2E tests until no bugs remain; only pause to report to the user when all relevant E2E checks pass or when a technical decision requires user input.
- When reporting a bug fix, summarize the root cause(s) of the issues encountered during investigation and fixing, along with the corresponding solution(s).

## Commit messages

Use the standard Conventional Commits shape: `<type>(<scope>): <summary>`.

- `type` is one of `feat`, `fix`, `refactor`, `perf`, `test`, `docs`, `build`, `chore`, `ci`, `revert`.
- `scope` is optional and names the affected package or area (`runner`, `httpapi`, `terminal`, `agentcatalog`, `web`, …).
- `summary` is an English imperative phrase, no trailing period, at most 72 characters. Start it with a lowercase word after the type.
- A body is optional. Leave one blank line after the summary, wrap at 72 columns, and explain why the change was made plus anything reviewers must know.
- Mark a breaking change with `!` after the type or scope and describe it in a `BREAKING CHANGE:` footer.
- Commit only what the task covers; split unrelated changes into separate commits.

## Agent skills

### Issue tracker

Issues live in this repo's GitHub Issues (`Slion2C/CCMemory`), managed with the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

Five canonical roles, each label string equal to its role name (`needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`). See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.
