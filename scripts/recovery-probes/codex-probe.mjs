#!/usr/bin/env node
// Codex native recovery probe, pinned to Codex CLI 0.164.0.
//
// Two separate evidence levels per case:
//
// 1. Native decoder (always runs, does not need auth). Each case gets an
//    isolated CODEX_HOME and CODEX_SQLITE_HOME and a fresh
//    `codex app-server --listen stdio://` process. The client sends
//    initialize, initialized, thread/resume by stable session ID, and
//    thread/turns/list with itemsView "full" (cursor pages, bounded). No turn
//    is started. Results: native accept or reject, thread identity, turn and
//    item counts, a digest of the full turn data, and sanitized error codes.
//
// 2. Local structural check (our own parser). Reported as a separate column.
//    It is not native evidence.
//
// --live adds a separate new-turn check: `codex exec resume <id> --json`. It
// runs only when `codex login status` reports a login. Without a login it is
// recorded as blocked_auth. No credential file is read or copied.
//
// Usage:
//   node scripts/recovery-probes/codex-probe.mjs [--live] [--codex-bin <path>] [--out <dir>]
// Options: --timeout-ms <n> (per request/CLI call, default 60000), --keep.
//
// Not generated and not tested here: compressed or non-JSONL references,
// state_*.sqlite, session_index.jsonl, history.jsonl, config.toml, auth.json.
// The package excludes them by design (ADR-0002).

import { randomUUID } from "node:crypto";
import { existsSync } from "node:fs";
import { mkdir, mkdtemp, readFile, readdir, rm, writeFile } from "node:fs/promises";
import { arch, platform, release, tmpdir } from "node:os";
import { dirname, join, relative, sep } from "node:path";
import {
  CODEX_PARENT_ENV,
  canonicalJson,
  childEnv,
  commandOk,
  parseEventStream,
  parseJsonl,
  redact,
  resolveCodexChain,
  run,
  sha256,
  sha256File,
  startRpc,
  timestampForFile,
} from "./lib.mjs";

const PINNED_VERSION = "codex-cli 0.164.0";
const DEFAULT_BIN = "C:\\Users\\Administrator\\AppData\\Local\\Programs\\OpenAI\\Codex\\bin\\codex.exe";
const GEN_PROMPT = "SYNTH-GEN-MARKER: reply with the single word ONE.";
const RESUME_MARKER = "SYNTH-RESUME-MARKER-9c1d";
const RESUME_PROMPT = `${RESUME_MARKER}: reply with the single word TWO.`;
const DATE_DIR = "sessions/2026/11/03";
const REPEATS = 3;

/** Write a case's files under a home and return their sizes and hashes. */
async function placeInto(home, files) {
  const placed = [];
  for (const f of files) {
    const path = join(home, f.rel);
    const buf = toBuf(f.lines);
    await mkdir(dirname(path), { recursive: true });
    await writeFile(path, buf);
    placed.push({ rel: f.rel, size: buf.length, sha256: sha256(buf) });
  }
  return placed;
}
const TS = "2026-11-03T10:00:00.000Z";

function parseArgs(argv) {
  const opts = {
    live: false,
    keep: false,
    codexBin: process.env.AGENTREPO_PROBE_CODEX_BIN ?? DEFAULT_BIN,
    timeoutMs: 60_000,
    out: null,
  };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === "--live") opts.live = true;
    else if (arg === "--keep") opts.keep = true;
    else if (arg === "--codex-bin") opts.codexBin = argv[++i];
    else if (arg === "--out") opts.out = argv[++i];
    else if (arg === "--timeout-ms") opts.timeoutMs = Number(argv[++i]);
    else throw new Error(`unknown argument: ${arg}`);
  }
  return opts;
}

/**
 * One paginated rollout (or a legacy one). Records carry the envelope
 * { ordinal, type, payload, timestamp }. The first ordinal is startOrdinal.
 * extraMeta is merged into the session_meta payload (history_base, history_mode).
 */
function rolloutLines({ stableId, startOrdinal = 0, cwd, tag, extraMeta = {}, legacy = false, turnId = randomUUID() }) {
  const meta = {
    id: stableId,
    timestamp: TS,
    cwd,
    originator: "synthetic-probe",
    cli_version: "0.164.0",
    source: "cli",
    model_provider: "openai",
    ...(legacy ? {} : { history_mode: "paginated" }),
    ...extraMeta,
  };
  const bodies = [
    ["session_meta", { payload: meta }],
    ["turn_context", { payload: { cwd, model: "synthetic-model" } }],
    ["event_msg", { payload: { type: "task_started", turn_id: turnId } }],
    ["event_msg", { payload: { type: "user_message", message: `${tag}-USER` } }],
    ["response_item", { payload: { type: "message", role: "user", content: [{ type: "input_text", text: `${tag}-USER` }] } }],
    ["response_item", { payload: { type: "message", role: "assistant", content: [{ type: "output_text", text: `${tag}-AGENT` }] } }],
    ["event_msg", { payload: { type: "agent_message", message: `${tag}-AGENT` } }],
    ["event_msg", { payload: { type: "task_complete", turn_id: turnId, last_agent_message: `${tag}-AGENT` } }],
  ];
  return bodies.map(([type, { payload }], i) => {
    const rec = { timestamp: TS, type, payload };
    if (!legacy) rec.ordinal = startOrdinal + i;
    return JSON.stringify(rec) + "\n";
  });
}

const RECORDS_PER_FILE = 8; // one session_meta plus one complete turn per file
const byteLen = (lines) => Buffer.byteLength(lines.join(""), "utf8");
const toBuf = (lines) => Buffer.from(lines.join(""), "utf8");
const rolloutName = (id) => `rollout-2026-11-03T10-00-00-${id}.jsonl`;

/** Build every case. Each case has main (physical ID), files [{rel, buf}], expectation and note. */
function buildCases(cwd) {
  const cases = [];
  const add = (c) => cases.push({ negative: false, ...c });

  {
    const S = randomUUID();
    add({ id: "standalone-legacy", note: "legacy rollout, no ordinal, no history_mode", expectedTurns: 1, main: S, stableId: S, files: [{ rel: `${DATE_DIR}/${rolloutName(S)}`, lines: rolloutLines({ stableId: S, cwd, tag: "LEG", legacy: true }) }] });
  }
  {
    const S = randomUUID();
    add({ id: "standalone-paginated", note: "paginated rollout starting at ordinal 0", expectedTurns: 1, main: S, stableId: S, files: [{ rel: `${DATE_DIR}/${rolloutName(S)}`, lines: rolloutLines({ stableId: S, cwd, tag: "PAG" }) }] });
  }
  {
    const S = randomUUID();
    add({ id: "archived-placement", note: "paginated rollout placed flat in archived_sessions/", expectedTurns: 1, main: S, stableId: S, files: [{ rel: `archived_sessions/${rolloutName(S)}`, lines: rolloutLines({ stableId: S, cwd, tag: "ARC" }) }] });
  }
  {
    const S = randomUUID();
    const P = randomUUID();
    const C = randomUUID();
    const pLines = rolloutLines({ stableId: S, cwd, tag: "P" });
    const cLines = rolloutLines({ stableId: S, startOrdinal: RECORDS_PER_FILE, cwd, tag: "C", extraMeta: { history_base: { thread_id: P, end_ordinal_exclusive: RECORDS_PER_FILE, end_byte_offset: byteLen(pLines) } } });
    add({ id: "chain-two-files-exact", note: "child inherits the whole parent prefix, child starts at the next ordinal", expectedTurns: 2, main: C, stableId: S, files: [{ rel: `${DATE_DIR}/${rolloutName(P)}`, lines: pLines }, { rel: `${DATE_DIR}/${rolloutName(C)}`, lines: cLines }] });
  }
  {
    const S = randomUUID();
    const A = randomUUID();
    const B = randomUUID();
    const C = randomUUID();
    const aLines = rolloutLines({ stableId: S, cwd, tag: "A" });
    const bLines = rolloutLines({ stableId: S, startOrdinal: RECORDS_PER_FILE, cwd, tag: "B", extraMeta: { history_base: { thread_id: A, end_ordinal_exclusive: RECORDS_PER_FILE, end_byte_offset: byteLen(aLines) } } });
    const cLines = rolloutLines({ stableId: S, startOrdinal: 2 * RECORDS_PER_FILE, cwd, tag: "C", extraMeta: { history_base: { thread_id: B, end_ordinal_exclusive: 2 * RECORDS_PER_FILE, end_byte_offset: byteLen(bLines) } } });
    add({ id: "chain-three-levels", note: "A <- B <- C, each base covers the whole parent", expectedTurns: 3, main: C, stableId: S, files: [{ rel: `${DATE_DIR}/${rolloutName(A)}`, lines: aLines }, { rel: `${DATE_DIR}/${rolloutName(B)}`, lines: bLines }, { rel: `${DATE_DIR}/${rolloutName(C)}`, lines: cLines }] });
  }
  {
    const S = randomUUID();
    const P = randomUUID();
    const C = randomUUID();
    const tail = rolloutLines({ stableId: S, startOrdinal: RECORDS_PER_FILE, cwd, tag: "TAIL" }).slice(0, 2);
    const pLines = [...rolloutLines({ stableId: S, cwd, tag: "P" }), ...tail];
    const cLines = rolloutLines({ stableId: S, startOrdinal: RECORDS_PER_FILE, cwd, tag: "C", extraMeta: { history_base: { thread_id: P, end_ordinal_exclusive: RECORDS_PER_FILE, end_byte_offset: byteLen(pLines.slice(0, RECORDS_PER_FILE)) } } });
    add({ id: "chain-parent-with-tail", note: "parent keeps two records beyond the inherited prefix", expectedTurns: 2, main: C, stableId: S, files: [{ rel: `${DATE_DIR}/${rolloutName(P)}`, lines: pLines }, { rel: `${DATE_DIR}/${rolloutName(C)}`, lines: cLines }] });
  }

  // Negative cases. Each must be rejected by the native decoder, or the mismatch is recorded.
  const twoFile = (name, note, { offsetDelta = 0, endOrdinal = RECORDS_PER_FILE, parentLines, dropParent = false } = {}) => {
    const S = randomUUID();
    const P = randomUUID();
    const C = randomUUID();
    const pLines = parentLines ? parentLines(S) : rolloutLines({ stableId: S, cwd, tag: "P" });
    const cLines = rolloutLines({ stableId: S, startOrdinal: RECORDS_PER_FILE, cwd, tag: "C", extraMeta: { history_base: { thread_id: P, end_ordinal_exclusive: endOrdinal, end_byte_offset: byteLen(pLines.slice(0, RECORDS_PER_FILE)) + offsetDelta } } });
    const files = [{ rel: `${DATE_DIR}/${rolloutName(C)}`, lines: cLines }];
    if (!dropParent) files.unshift({ rel: `${DATE_DIR}/${rolloutName(P)}`, lines: pLines });
    add({ id: name, note, negative: true, main: C, stableId: S, files });
  };
  twoFile("negative-offset-off-by-one", "end_byte_offset one byte past the newline", { offsetDelta: 1 });
  twoFile("negative-ordinal-mismatch", "end_ordinal_exclusive disagrees with the offset", { endOrdinal: RECORDS_PER_FILE + 1 });
  twoFile("negative-ordinal-gap", "parent ordinals skip 3", {
    parentLines: (S) => rolloutLines({ stableId: S, cwd, tag: "GAP" }).map((l, i) => (i >= 3 ? l.replace(/"ordinal":\d+/, `"ordinal":${i + 1}`) : l)),
  });
  twoFile("negative-missing-base", "parent rollout omitted from the package", { dropParent: true });

  {
    // Two rollouts whose history_base point at each other. Each offset is the
    // first-line length of the other file, so the offsets are iterated to a fixed point.
    const S = randomUUID();
    const X = randomUUID();
    const Y = randomUUID();
    const mk = (id, base, off) => rolloutLines({ stableId: S, cwd, tag: "CYC", extraMeta: { history_base: { thread_id: base, end_ordinal_exclusive: 1, end_byte_offset: off } } }).slice(0, 1).concat(rolloutLines({ stableId: S, startOrdinal: 1, cwd, tag: "CYC" }).slice(1)).map((l) => l);
    let xo = 1;
    let yo = 1;
    let xl;
    let yl;
    for (let i = 0; i < 10; i++) {
      xl = mk(X, Y, xo);
      yl = mk(Y, X, yo);
      xo = byteLen(yl.slice(0, 1));
      yo = byteLen(xl.slice(0, 1));
    }
    if (byteLen(yl.slice(0, 1)) !== xo || byteLen(xl.slice(0, 1)) !== yo) throw new Error("cycle fixture did not converge");
    add({ id: "negative-cycle", note: "two rollouts whose history_base reference each other", negative: true, main: X, stableId: S, files: [{ rel: `${DATE_DIR}/${rolloutName(X)}`, lines: xl }, { rel: `${DATE_DIR}/${rolloutName(Y)}`, lines: yl }] });
  }
  {
    const S = randomUUID();
    const M = randomUUID();
    add({ id: "negative-invalid-jsonl", note: "main rollout with a garbage line", negative: true, main: M, stableId: S, files: [{ rel: `${DATE_DIR}/${rolloutName(M)}`, lines: [...rolloutLines({ stableId: S, cwd, tag: "BAD" }).slice(0, 2), "not json at all\n"] }] });
  }
  {
    const M = randomUUID();
    add({ id: "negative-empty-main", note: "main rollout is an empty file", negative: true, main: M, stableId: randomUUID(), files: [{ rel: `${DATE_DIR}/${rolloutName(M)}`, lines: [] }] });
  }
  {
    const S = randomUUID();
    const M = randomUUID();
    add({ id: "negative-no-session-meta", note: "first record is turn_context, not session_meta", negative: true, main: M, stableId: S, files: [{ rel: `${DATE_DIR}/${rolloutName(M)}`, lines: rolloutLines({ stableId: S, cwd, tag: "NOMETA" }).slice(1) }] });
  }
  {
    const S = randomUUID();
    const P = randomUUID();
    const C = randomUUID();
    const pLines = rolloutLines({ stableId: S, cwd, tag: "P" });
    const cLines = rolloutLines({ stableId: S, startOrdinal: RECORDS_PER_FILE, cwd, tag: "C", legacy: true, extraMeta: { history_base: { thread_id: P, end_ordinal_exclusive: RECORDS_PER_FILE, end_byte_offset: byteLen(pLines.slice(0, RECORDS_PER_FILE)) } } });
    add({ id: "negative-history-mode-legacy", note: "child has history_base but no paginated history_mode", negative: true, main: C, stableId: S, files: [{ rel: `${DATE_DIR}/${rolloutName(P)}`, lines: pLines }, { rel: `${DATE_DIR}/${rolloutName(C)}`, lines: cLines }] });
  }
  return cases;
}

const NOT_GENERATED = [
  { item: "compressed or non-JSONL history reference (.zst)", status: "unsupported", reason: "ADR-0002 leaves non-JSONL physical dependencies unsupported; no fixture generated" },
  { item: "state_*.sqlite native index", status: "excluded_by_design_untested", reason: "not packaged (ADR-0002); CODEX_SQLITE_HOME is isolated per case, no database generated" },
  { item: "session_index.jsonl", status: "excluded_by_design_untested", reason: "not packaged; no fixture generated" },
  { item: "history.jsonl", status: "excluded_by_design_untested", reason: "global history not packaged; no fixture generated" },
  { item: "config.toml", status: "excluded_by_design_untested", reason: "target-local config; never copied or read" },
  { item: "auth.json", status: "excluded_by_design_untested", reason: "credentials never copied or read" },
];

function safeText(text, roots) {
  let out = String(text ?? "");
  for (const root of roots) out = out.split(root).join("<root>");
  return redact(out).slice(0, 160);
}

function summarizeResponse(msg, roots) {
  if (msg.result !== undefined) return { ok: true, resultKeys: Object.keys(msg.result ?? {}).sort() };
  if (msg.error) return { ok: false, errorCode: msg.error.code ?? null, errorMessage: safeText(msg.error.message, roots) };
  if (msg.timedOut) return { ok: false, errorCode: "timeout" };
  if (msg.transportClosed) return { ok: false, errorCode: "transport_closed" };
  return { ok: false, errorCode: "unknown" };
}

/** Native decoder: app-server with isolated homes. No turn is started and no auth is needed. */
async function nativeDecode({ bin, caseRoot, cwd, stableId, timeoutMs, roots }) {
  const home = join(caseRoot, "codex-home");
  const sqlite = join(caseRoot, "sqlite-home");
  await mkdir(home, { recursive: true });
  await mkdir(sqlite, { recursive: true });
  const client = startRpc(bin, ["app-server", "--listen", "stdio://"], {
    cwd,
    env: childEnv(CODEX_PARENT_ENV, { CODEX_HOME: home, CODEX_SQLITE_HOME: sqlite }),
  });
  const out = { initialize: null, resume: null, turnsList: null, accepted: false, transport: null };
  try {
    const init = await client.request("initialize", { clientInfo: { name: "recovery-probe", version: "1.0.0" } }, timeoutMs);
    out.initialize = summarizeResponse(init, roots);
    if (!init.result) return out;
    client.notify("initialized");

    const resume = await client.request("thread/resume", { threadId: stableId }, timeoutMs);
    out.resume = { ...summarizeResponse(resume, roots), threadIdMatched: resume.result?.thread?.id === stableId };
    if (!resume.result) return out;

    const data = [];
    let cursor;
    let pages = 0;
    let turnsError = null;
    let morePages = false;
    for (;;) {
      if (pages >= 10) {
        morePages = true;
        break;
      }
      const params = { threadId: stableId, limit: 50, itemsView: "full", sortDirection: "asc" };
      if (cursor) params.cursor = cursor;
      const page = await client.request("thread/turns/list", params, timeoutMs);
      pages++;
      if (!page.result) {
        turnsError = summarizeResponse(page, roots);
        break;
      }
      data.push(...(page.result.data ?? []));
      cursor = page.result.nextCursor;
      if (!cursor) break;
    }
    const itemCount = data.reduce((n, t) => n + (Array.isArray(t.items) ? t.items.length : 0), 0);
    // Type names and status enums only. Item text is never recorded.
    const itemTypes = {};
    const turnStatuses = {};
    for (const t of data) {
      turnStatuses[String(t.status ?? "none")] = (turnStatuses[String(t.status ?? "none")] ?? 0) + 1;
      for (const it of Array.isArray(t.items) ? t.items : []) {
        const k = String(it.type ?? "none");
        itemTypes[k] = (itemTypes[k] ?? 0) + 1;
      }
    }
    out.turnsList = {
      ok: turnsError === null && !morePages,
      pages,
      turnCount: data.length,
      itemCount,
      itemTypes,
      turnStatuses,
      fullItemsDigest: sha256(Buffer.from(canonicalJson(data))),
      error: turnsError,
      paginationTruncated: morePages,
    };
    out.accepted = out.resume.ok && out.resume.threadIdMatched && out.turnsList.ok && data.length > 0;
    return out;
  } finally {
    out.transport = { ...client.state(), stderrTail: safeText(client.stderrText(), roots) };
    client.close();
  }
}

async function versionGate(bin, root) {
  if (!existsSync(bin)) return { ok: false, status: "blocked_cli_missing", version: null };
  const env = childEnv(CODEX_PARENT_ENV, { CODEX_HOME: join(root, "gate-home"), CODEX_SQLITE_HOME: join(root, "gate-sqlite") });
  const res = await run(bin, ["--version"], { env, cwd: root, timeoutMs: 30_000 });
  const version = res.stdout.trim();
  if (!commandOk(res)) return { ok: false, status: "blocked_version_check_failed", version: null };
  if (version !== PINNED_VERSION) return { ok: false, status: "blocked_version", version };
  return { ok: true, status: "ok", version };
}

async function loginGate(bin, root) {
  const home = join(root, "login-home");
  const sqlite = join(root, "login-sqlite");
  await mkdir(home, { recursive: true });
  await mkdir(sqlite, { recursive: true });
  const env = childEnv(CODEX_PARENT_ENV, { CODEX_HOME: home, CODEX_SQLITE_HOME: sqlite });
  const res = await run(bin, ["login", "status"], { env, cwd: root, timeoutMs: 30_000 });
  // The CLI exits 1 for "Not logged in", so the exit code alone is not the verdict.
  // Timeouts, spawn errors and truncation are still check failures.
  if (res.timedOut || res.spawnError || res.truncated.stdout || res.truncated.stderr) {
    return { loggedIn: false, status: "blocked_auth_check_failed", exitCode: res.code };
  }
  // Read the verdict only. The raw text can contain masked key material and is never stored.
  const text = res.stdout + res.stderr;
  if (/not logged in/i.test(text)) return { loggedIn: false, status: "not_logged_in", exitCode: res.code };
  if (res.code === 0 && /logged in/i.test(text)) return { loggedIn: true, status: "logged_in", exitCode: res.code };
  return { loggedIn: false, status: "blocked_auth_check_failed", exitCode: res.code };
}

function rewriteCodexCwd(buf, newCwd) {
  const { records } = parseJsonl(buf);
  return Buffer.from(
    records
      .map((r) => {
        if ((r.type === "session_meta" || r.type === "turn_context") && r.payload && typeof r.payload.cwd === "string") r.payload.cwd = newCwd;
        return JSON.stringify(r) + "\n";
      })
      .join(""),
    "utf8",
  );
}

async function listRollouts(home) {
  const out = [];
  async function walk(dir) {
    if (!existsSync(dir)) return;
    for (const e of await readdir(dir, { withFileTypes: true })) {
      const full = join(dir, e.name);
      if (e.isDirectory()) await walk(full);
      else if (/^rollout-.*\.jsonl$/.test(e.name)) out.push(full);
    }
  }
  await walk(join(home, "sessions"));
  return out;
}

/**
 * Live new-turn check. Generates a source rollout, copies it to a separate home
 * with a different cwd, runs `codex exec resume`, and requires:
 * exit 0 without timeout, a thread.started event whose thread_id matches (parsed
 * from JSON events), a new user_message record with the marker, and a
 * task_complete record after that marker.
 */
async function liveNewTurn({ bin, root, timeoutMs }) {
  const srcHome = join(root, "live-source-home");
  const srcSqlite = join(root, "live-source-sqlite");
  const srcCwd = join(root, "live", "Source Work.v1");
  const tgtHome = join(root, "live-target-home");
  const tgtSqlite = join(root, "live-target-sqlite");
  const tgtCwd = join(root, "live", "Target Work.v2");
  for (const d of [srcHome, srcSqlite, srcCwd, tgtHome, tgtSqlite, tgtCwd]) await mkdir(d, { recursive: true });

  const gen = await run(bin, ["exec", "--skip-git-repo-check", "--json", "-C", srcCwd, GEN_PROMPT], {
    cwd: srcCwd,
    env: childEnv(CODEX_PARENT_ENV, { CODEX_HOME: srcHome, CODEX_SQLITE_HOME: srcSqlite }),
    timeoutMs,
  });
  const rollouts = await listRollouts(srcHome);
  if (!commandOk(gen) || rollouts.length !== 1) {
    return { status: "blocked_source_generation", generationExitCode: gen.code, rolloutCount: rollouts.length };
  }
  const srcBuf = await readFile(rollouts[0]);
  const threadId = parseJsonl(srcBuf).records[0]?.payload?.id;
  const rel = relative(srcHome, rollouts[0]).split(sep).join("/");
  const tgtPath = join(tgtHome, rel);
  await mkdir(dirname(tgtPath), { recursive: true });
  await writeFile(tgtPath, rewriteCodexCwd(srcBuf, tgtCwd));

  const before = (await readFile(tgtPath)).length;
  const res = await run(bin, ["exec", "resume", threadId, "--skip-git-repo-check", "--json", RESUME_PROMPT], {
    cwd: tgtCwd,
    env: childEnv(CODEX_PARENT_ENV, { CODEX_HOME: tgtHome, CODEX_SQLITE_HOME: tgtSqlite }),
    timeoutMs,
  });
  const { events } = parseEventStream(res.stdout);
  const threadStarted = events.some((e) => e.type === "thread.started" && e.thread_id === threadId);
  const afterBuf = await readFile(tgtPath);
  const newRecords = parseJsonl(afterBuf.subarray(before)).records;
  const markerIdx = newRecords.findIndex((r) => r.payload?.type === "user_message" && String(r.payload?.message ?? "").includes(RESUME_MARKER));
  const completeIdx = newRecords.findIndex((r, i) => i > markerIdx && markerIdx >= 0 && r.payload?.type === "task_complete");
  return {
    status: commandOk(res) && threadStarted && afterBuf.length > before && markerIdx >= 0 && completeIdx > markerIdx ? "passed" : "failed",
    resume: { exitCode: res.code, timedOut: res.timedOut, truncated: res.truncated.stdout, threadStartedEventMatched: threadStarted, eventCount: events.length, nonJsonLines: parseEventStream(res.stdout).nonJson },
    transcript: { bytesBefore: before, bytesAfter: afterBuf.length, newRecords: newRecords.length, markerRecordFound: markerIdx >= 0, taskCompleteAfterMarker: completeIdx > markerIdx },
  };
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  const runId = `codex-${timestampForFile()}`;
  const outDir = opts.out ?? join(tmpdir(), "recovery-probe-evidence", runId);
  await mkdir(outDir, { recursive: true });
  const root = await mkdtemp(join(tmpdir(), "rp-codex-"));
  const roots = [root];
  const evidence = {
    schema: "recovery-probe/codex/2",
    runId,
    mode: opts.live ? "live" : "offline",
    generatedAt: new Date().toISOString(),
    os: { platform: platform(), release: release(), arch: arch() },
    cli: { pinned: PINNED_VERSION, binary: basename(opts.codexBin), binarySha256: null, reported: null, gate: null },
    auth: { loginStatus: "not_checked" },
    cases: [],
    notGenerated: NOT_GENERATED,
    liveNewTurn: null,
    summary: {},
  };

  try {
    if (existsSync(opts.codexBin)) evidence.cli.binarySha256 = await sha256File(opts.codexBin);
    const vg = await versionGate(opts.codexBin, root);
    evidence.cli.reported = vg.version;
    evidence.cli.gate = vg.status;

    const cwd = join(root, "Synthetic Work.v1");
    await mkdir(cwd, { recursive: true });
    for (const c of buildCases(cwd)) {
      const caseRoot = join(root, "cases", c.id);
      const placed = await placeInto(join(caseRoot, "rep-0", "codex-home"), c.files);

      // Local structural check (our parser). Reported separately from native evidence.
      const byId = new Map();
      for (const f of c.files) {
        const physical = f.rel.match(/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.jsonl$/)?.[1];
        byId.set(physical, toBuf(f.lines));
      }
      const local = resolveCodexChain(byId, c.main);

      // Native decoder. Runs only if the pinned binary matches the version. The
      // decode runs REPEATS times in fresh homes, because one run of the
      // off-by-one case was accepted and another was rejected.
      const repeats = [];
      if (vg.ok) {
        for (let r = 0; r < REPEATS; r++) {
          const rc = join(caseRoot, `rep-${r}`);
          if (r > 0) await placeInto(join(rc, "codex-home"), c.files);
          repeats.push(await nativeDecode({ bin: opts.codexBin, caseRoot: rc, cwd, stableId: c.stableId, timeoutMs: opts.timeoutMs, roots }));
        }
      }
      const native = repeats[0] ?? { status: vg.status };
      const acceptedVotes = repeats.filter((x) => x.accepted).length;
      // Verdicts keep native results and fixture expectations separate. A native
      // accept on a negative fixture is reported as unexpected, not hidden.
      const nativeTurns = native.turnsList?.turnCount;
      let verdict;
      if (!vg.ok) verdict = vg.status;
      else if (acceptedVotes !== 0 && acceptedVotes !== REPEATS) verdict = "native_unstable";
      else if (c.negative) verdict = acceptedVotes ? "native_accepted_unexpected" : "native_rejected";
      else if (acceptedVotes === 0) verdict = "native_rejected_unexpected";
      else if (c.expectedTurns === nativeTurns) verdict = "native_verified_turns";
      else verdict = "native_accepted_partial_turns";
      const expectationMet = vg.ok ? (c.negative ? verdict === "native_rejected" : verdict === "native_verified_turns") : null;
      const verified = verdict === "native_verified_turns";
      evidence.cases.push({
        id: c.id,
        note: c.note,
        expectation: c.negative ? "expected-to-be-rejected" : "expected-to-be-accepted",
        files: placed,
        local: { ok: local.ok, reason: local.reason, chainLength: local.order.length, evidenceLevel: "local_structural_not_native" },
        native,
        repeats: repeats.map((x) => ({
          accepted: Boolean(x.accepted),
          initialize: x.initialize?.ok ?? null,
          resumeOk: x.resume?.ok ?? null,
          resumeErrorCode: x.resume?.errorCode ?? null,
          turnCount: x.turnsList?.turnCount ?? null,
          itemCount: x.turnsList?.itemCount ?? null,
          fullItemsDigest: x.turnsList?.fullItemsDigest ?? null,
          turnsErrorCode: x.turnsList?.error?.errorCode ?? null,
        })),
        acceptedVotes: `${acceptedVotes}/${repeats.length}`,
        expectedTurns: c.expectedTurns ?? null,
        verdict,
        nativeVerified: verified,
        itemsDecoded: (native.turnsList?.itemCount ?? 0) > 0,
        nativeExpectationMet: expectationMet,
        completeness: verified
          ? "partial: turn count matches the fixture; no reference export, so item-level completeness is not proven. digest is for repeatability only"
          : "not_established: see verdict",
      });
    }

    // Separate new-turn check. Needs login. The native decoder above does not.
    if (opts.live) {
      if (!vg.ok) {
        evidence.liveNewTurn = { status: vg.status };
      } else {
        const lg = await loginGate(opts.codexBin, root);
        evidence.auth.loginStatus = lg.status;
        evidence.liveNewTurn = lg.loggedIn ? await liveNewTurn({ bin: opts.codexBin, root, timeoutMs: opts.timeoutMs }) : { status: "blocked_auth", loginStatus: lg.status };
      }
    } else {
      evidence.liveNewTurn = { status: "not_requested" };
    }

    const byVerdict = {};
    for (const c of evidence.cases) (byVerdict[c.verdict] ??= []).push(c.id);
    evidence.summary = {
      verdicts: byVerdict,
      nativeUnstable: evidence.cases.filter((c) => c.verdict === "native_unstable").map((c) => c.id),
      nativeExpectationMismatches: evidence.cases.filter((c) => c.nativeExpectationMet === false).map((c) => c.id),
      localDisagreesWithNative: evidence.cases.filter((c) => c.local.ok !== (c.native.accepted === true)).map((c) => c.id),
      note: "local_structural results are our parser only. They are not native evidence.",
    };

    const text = redact(JSON.stringify(evidence, null, 2));
    const evidencePath = join(outDir, `${runId}.json`);
    await writeFile(evidencePath, text + "\n");
    console.log(`evidence: ${evidencePath}`);
    console.log(`mode=${evidence.mode} version=${evidence.cli.reported} gate=${evidence.cli.gate} liveNewTurn=${evidence.liveNewTurn?.status}`);
    for (const c of evidence.cases) {
      const n = c.native;
      console.log(
        `${c.id.padEnd(30)} local=${c.local.ok} native=${n.accepted === undefined ? n.status : n.accepted} ` +
          `turns=${n.turnsList?.turnCount ?? "-"} items=${n.turnsList?.itemCount ?? "-"} ` +
          `resumeErr=${n.resume?.errorCode ?? "-"} expectationMet=${c.nativeExpectationMet}`,
      );
    }
  } finally {
    if (!opts.keep) await rm(root, { recursive: true, force: true });
    else console.log(`kept temp root: ${root}`);
  }
}

function basename(p) {
  return String(p).split(/[\\/]/).pop();
}

main().catch((err) => {
  console.error(`codex-probe failed: ${redact(err.stack ?? String(err))}`);
  process.exitCode = 1;
});
