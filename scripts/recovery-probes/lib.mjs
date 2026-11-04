// Shared helpers for the native recovery probes.
//
// Everything here is bounded: child processes get a timeout and an output cap,
// evidence is redacted before it is written, and the decoder checks are pure
// functions so they can run offline and in unit tests.
//
// ESM, Node built-ins only.

import { spawn, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { readdir, readFile, stat } from "node:fs/promises";
import { join, relative, sep } from "node:path";

export const DEFAULT_TIMEOUT_MS = 120_000;
export const DEFAULT_CAP_BYTES = 256 * 1024;

// Variables that tie a child CLI to its parent session. Auth variables
// (CLAUDE_CODE_OAUTH_TOKEN, ANTHROPIC_*, OPENAI_*) are kept on purpose: the
// probe must see the same inherited login a real device would.
export const CLAUDE_PARENT_ENV = [
  "CLAUDECODE",
  "CLAUDE_CODE_SESSION_ID",
  "CLAUDE_CODE_ENTRYPOINT",
  "CLAUDE_CODE_EXECPATH",
  "CLAUDE_PID",
  "CLAUDE_CODE_MESSAGING_SOCKET",
  "CLAUDE_CODE_MESSAGING_TOKEN",
  "CLAUDE_CODE_CHILD_SESSION",
  "CLAUDE_CODE_SESSION_ATTENDED",
  "CLAUDE_EFFORT",
  "CLAUDE_CONFIG_DIR",
];

// CODEX_HOME and CODEX_SQLITE_HOME are stripped so an inherited value can never
// point a probe at a real user home or database. Each probe sets both itself.
export const CODEX_PARENT_ENV = [
  "CODEX_HOME",
  "CODEX_SQLITE_HOME",
  "CODEX_SESSION_ID",
  "CODEX_THREAD_ID",
  "CODEX_TOOL_CALL_ID",
  "CODEX_INTERNAL_ORIGINATOR_OVERRIDE",
];

/** Environment for a child process: parent-session markers removed, overrides applied. */
export function childEnv(stripNames, overrides = {}) {
  const env = { ...process.env };
  for (const name of stripNames) delete env[name];
  return { ...env, ...overrides };
}

function killTree(child) {
  if (!child || !child.pid) return;
  if (process.platform === "win32") {
    spawnSync("taskkill", ["/pid", String(child.pid), "/T", "/F"], { windowsHide: true, timeout: 15_000 });
  } else {
    child.kill("SIGKILL");
  }
}

/**
 * True only when a run exited 0 with no timeout, no spawn error, and complete
 * stdout. A parsed field from a timed-out or truncated run is not evidence.
 */
export function commandOk(res) {
  return res.code === 0 && !res.timedOut && !res.spawnError && !res.truncated.stdout;
}

/**
 * Run a command without a shell. Stdin is closed, output is capped, and the
 * whole process tree is killed when the timeout expires.
 * Resolves (never rejects) with { code, signal, timedOut, stdout, stderr, truncated, durationMs, spawnError }.
 */
export function run(cmd, args, opts = {}) {
  const { cwd, env, timeoutMs = DEFAULT_TIMEOUT_MS, capBytes = DEFAULT_CAP_BYTES } = opts;
  const started = Date.now();
  return new Promise((resolve) => {
    let child;
    try {
      child = spawn(cmd, args, { cwd, env, windowsHide: true, shell: false, stdio: ["ignore", "pipe", "pipe"] });
    } catch (err) {
      resolve({ code: null, signal: null, timedOut: false, stdout: "", stderr: "", truncated: { stdout: false, stderr: false }, durationMs: 0, spawnError: err.code ?? err.message });
      return;
    }
    const bufs = { stdout: [], stderr: [] };
    const lens = { stdout: 0, stderr: 0 };
    const truncated = { stdout: false, stderr: false };
    for (const name of ["stdout", "stderr"]) {
      child[name].on("data", (chunk) => {
        const room = capBytes - lens[name];
        if (room <= 0) {
          truncated[name] = true;
          return;
        }
        const kept = chunk.subarray(0, room);
        bufs[name].push(kept);
        lens[name] += kept.length;
        if (chunk.length > room) truncated[name] = true;
      });
    }
    let timedOut = false;
    const timer = setTimeout(() => {
      timedOut = true;
      killTree(child);
    }, timeoutMs);
    child.on("error", (err) => {
      clearTimeout(timer);
      resolve({ code: null, signal: null, timedOut, stdout: "", stderr: "", truncated, durationMs: Date.now() - started, spawnError: err.code ?? err.message });
    });
    child.on("close", (code, signal) => {
      clearTimeout(timer);
      resolve({
        code,
        signal,
        timedOut,
        stdout: Buffer.concat(bufs.stdout).toString("utf8"),
        stderr: Buffer.concat(bufs.stderr).toString("utf8"),
        truncated,
        durationMs: Date.now() - started,
        spawnError: null,
      });
    });
  });
}

/**
 * Minimal newline-delimited JSON-RPC client over a child's stdio. Requests get
 * a bounded wait each. A process that exits or emits a non-JSON line yields a
 * protocol error, not a hang.
 */
export function startRpc(cmd, args, opts = {}) {
  const { cwd, env, capBytes = DEFAULT_CAP_BYTES } = opts;
  const child = spawn(cmd, args, { cwd, env, windowsHide: true, shell: false, stdio: ["pipe", "pipe", "pipe"] });
  child.stdin.on("error", () => {});
  const pending = new Map();
  const notifications = [];
  const stderrChunks = [];
  let stderrBytes = 0;
  let stdoutBuf = "";
  let stdoutBytes = 0;
  let nextId = 1;
  let exited = null;
  let protocolError = null;

  child.stdout.on("data", (chunk) => {
    stdoutBytes += chunk.length;
    if (stdoutBytes > capBytes * 64) {
      protocolError = "stdout_cap_exceeded";
      killTree(child);
      return;
    }
    stdoutBuf += chunk.toString("utf8");
    let nl;
    while ((nl = stdoutBuf.indexOf("\n")) >= 0) {
      const line = stdoutBuf.slice(0, nl).trim();
      stdoutBuf = stdoutBuf.slice(nl + 1);
      if (!line) continue;
      let msg;
      try {
        msg = JSON.parse(line);
      } catch {
        protocolError = protocolError ?? "non_json_line";
        continue;
      }
      if (msg.id !== undefined && pending.has(msg.id)) {
        const p = pending.get(msg.id);
        pending.delete(msg.id);
        clearTimeout(p.timer);
        p.resolve(msg);
      } else if (typeof msg.method === "string" && notifications.length < 200) {
        notifications.push(msg.method.slice(0, 120));
      }
    }
  });
  child.stderr.on("data", (chunk) => {
    if (stderrBytes < capBytes) {
      const kept = chunk.subarray(0, capBytes - stderrBytes);
      stderrChunks.push(kept);
      stderrBytes += kept.length;
    }
  });
  child.on("error", (err) => {
    exited = { error: err.code ?? err.message };
    for (const p of pending.values()) {
      clearTimeout(p.timer);
      p.resolve({ transportClosed: true });
    }
    pending.clear();
  });
  child.on("close", (code, signal) => {
    exited = { code, signal };
    for (const p of pending.values()) {
      clearTimeout(p.timer);
      p.resolve({ transportClosed: true });
    }
    pending.clear();
  });

  return {
    /** Resolves with the response message, or { timedOut } / { transportClosed }. Never rejects. */
    request(method, params, timeoutMs) {
      const id = nextId++;
      return new Promise((resolve) => {
        if (exited) {
          resolve({ transportClosed: true });
          return;
        }
        const timer = setTimeout(() => {
          pending.delete(id);
          resolve({ timedOut: true });
        }, timeoutMs);
        pending.set(id, { resolve, timer });
        const msg = { id, method };
        if (params !== undefined) msg.params = params;
        child.stdin.write(JSON.stringify(msg) + "\n");
      });
    },
    notify(method, params) {
      if (exited) return;
      const msg = { method };
      if (params !== undefined) msg.params = params;
      child.stdin.write(JSON.stringify(msg) + "\n");
    },
    close() {
      killTree(child);
    },
    stderrText() {
      return Buffer.concat(stderrChunks).toString("utf8");
    },
    state() {
      return { exited, protocolError, notifications: notifications.slice(0, 50) };
    },
  };
}

const SECRET_NAME_RE = /(KEY|TOKEN|SECRET|PASSWORD|AUTH|CREDENTIAL)/i;

/**
 * Remove known secret values and token-shaped strings before text reaches
 * evidence. Values come from the current environment, so an inherited
 * credential is scrubbed even when it is never printed by name.
 */
export function redact(text) {
  let out = String(text ?? "");
  for (const [name, value] of Object.entries(process.env)) {
    if (SECRET_NAME_RE.test(name) && value && value.length >= 8) {
      out = out.split(value).join("[REDACTED]");
    }
  }
  return out
    .replace(/sk-[A-Za-z0-9_-]{8,}/g, "[REDACTED]")
    .replace(/Bearer\s+[A-Za-z0-9._~+/-]+=*/gi, "Bearer [REDACTED]")
    .replace(/arp_[A-Za-z0-9_-]{8,}/g, "[REDACTED]");
}

export function sha256(buf) {
  return createHash("sha256").update(buf).digest("hex");
}

export async function sha256File(path) {
  return sha256(await readFile(path));
}

/** Recursively list files with size, sha256 and mtime, sorted by relative path. */
export async function listTree(root) {
  const out = [];
  async function walk(dir) {
    for (const entry of await readdir(dir, { withFileTypes: true })) {
      const full = join(dir, entry.name);
      if (entry.isDirectory()) {
        await walk(full);
      } else if (entry.isFile()) {
        const buf = await readFile(full);
        const info = await stat(full);
        out.push({
          rel: relative(root, full).split(sep).join("/"),
          size: buf.length,
          sha256: sha256(buf),
          mtimeMs: Math.round(info.mtimeMs),
        });
      }
    }
  }
  await walk(root);
  return out.sort((a, b) => (a.rel < b.rel ? -1 : a.rel > b.rel ? 1 : 0));
}

/** Parse every non-empty line as JSON. Returns { ok, records, error }. */
export function parseJsonl(buf) {
  const text = buf.toString("utf8");
  const records = [];
  const lines = text.split("\n");
  for (let i = 0; i < lines.length; i++) {
    if (lines[i].trim() === "") continue;
    try {
      records.push(JSON.parse(lines[i]));
    } catch {
      return { ok: false, records, error: `line ${i + 1} is not JSON` };
    }
  }
  return { ok: true, records, error: null };
}

/** Stable JSON with sorted object keys, so digests do not depend on key order. */
export function canonicalJson(value) {
  if (Array.isArray(value)) return `[${value.map(canonicalJson).join(",")}]`;
  if (value && typeof value === "object") {
    return `{${Object.keys(value).sort().map((k) => `${JSON.stringify(k)}:${canonicalJson(value[k])}`).join(",")}}`;
  }
  return JSON.stringify(value);
}

/** Claude Code names a project directory by replacing every non-alphanumeric code point with '-'. */
export function encodeClaudeProjectDir(cwd) {
  return cwd.replace(/[^A-Za-z0-9]/gu, "-");
}

/** Return a copy of a Claude JSONL file where every top-level cwd is set to newCwd. */
export function rewriteClaudeCwd(buf, newCwd) {
  const { ok, records, error } = parseJsonl(buf);
  if (!ok) throw new Error(`cannot rewrite cwd: ${error}`);
  const lines = records.map((record) => {
    if (typeof record.cwd === "string") record.cwd = newCwd;
    return JSON.stringify(record);
  });
  return Buffer.from(lines.join("\n") + "\n", "utf8");
}

/**
 * Claude history closure: every non-null parentUuid must resolve to a uuid in
 * the same file. A file with a dangling parent cannot rebuild the conversation.
 */
export function checkClaudeClosure(records) {
  const uuids = new Set(records.map((r) => r.uuid).filter(Boolean));
  const dangling = records.filter((r) => typeof r.parentUuid === "string" && r.parentUuid !== "" && !uuids.has(r.parentUuid)).length;
  return { ok: dangling === 0 && records.length > 0, records: records.length, dangling };
}

/**
 * Check one Codex history_base prefix against the complete parent rollout.
 *
 * - end_byte_offset must land just after a newline.
 * - The prefix must be JSONL with an integer `ordinal` on every record.
 * - Ordinals must be consecutive from the file's first record. That first
 *   ordinal is not required to be 0, because a paginated file can start after
 *   an inherited prefix.
 * - The last ordinal + 1 must equal end_ordinal_exclusive.
 */
export function checkCodexPrefix(parentBuf, endOrdinal, endByteOffset) {
  if (!Number.isSafeInteger(endByteOffset) || endByteOffset <= 0 || !Number.isSafeInteger(endOrdinal)) {
    return { ok: false, reason: "offset_invalid" };
  }
  if (endByteOffset > parentBuf.length) return { ok: false, reason: "offset_past_eof" };
  const prefix = parentBuf.subarray(0, endByteOffset);
  if (prefix[prefix.length - 1] !== 0x0a) return { ok: false, reason: "not_line_boundary" };
  const parsed = parseJsonl(prefix);
  if (!parsed.ok) return { ok: false, reason: "prefix_not_jsonl" };
  const recs = parsed.records;
  if (recs.length === 0) return { ok: false, reason: "empty_prefix" };
  const first = recs[0].ordinal;
  if (!Number.isSafeInteger(first)) return { ok: false, reason: "ordinal_missing" };
  for (let i = 0; i < recs.length; i++) {
    const ord = recs[i].ordinal;
    if (!Number.isSafeInteger(ord)) return { ok: false, reason: "ordinal_missing" };
    if (ord !== first + i) return { ok: false, reason: "ordinal_gap", at: i };
  }
  const last = first + recs.length - 1;
  if (last + 1 !== endOrdinal) return { ok: false, reason: "ordinal_mismatch", firstOrdinal: first, lastOrdinal: last };
  return { ok: true, reason: null, prefixSha256: sha256(prefix), firstOrdinal: first, lastOrdinal: last, lines: recs.length };
}

const MAX_CHAIN = 256;

/**
 * Walk a Codex history_base chain from the main rollout to its root.
 *
 * files: Map<physicalRolloutId, Buffer>. Returns { ok, reason, order }, where
 * order lists physical IDs from main to root.
 *
 * Every file must parse as JSONL and start with session_meta. Each base must
 * carry history_mode "paginated" and the same stable session id. A cycle is
 * reported as "cycle" before any prefix check, so a cyclic fixture cannot pass
 * or fail for a different reason.
 */
export function resolveCodexChain(files, mainId) {
  const order = [mainId];
  const visited = new Set([mainId]);
  let current = mainId;
  let sessionId = null;
  const fail = (reason) => ({ ok: false, reason, order });
  for (;;) {
    const buf = files.get(current);
    if (!buf) return fail("missing_file");
    const parsed = parseJsonl(buf);
    if (!parsed.ok) return fail("invalid_jsonl");
    if (parsed.records.length === 0) return fail("empty_file");
    const first = parsed.records[0];
    if (first.type !== "session_meta" || typeof first.payload?.id !== "string") return fail("invalid_session_meta");
    if (sessionId === null) sessionId = first.payload.id;
    if (first.payload.id !== sessionId) return fail("session_id_mismatch");
    const base = first.payload.history_base;
    if (base === undefined || base === null) return { ok: true, reason: null, order };
    if (first.payload.history_mode !== "paginated") return fail("history_mode_not_paginated");
    if (typeof base.thread_id !== "string") return fail("base_invalid");
    const parentId = base.thread_id;
    if (visited.has(parentId)) return fail("cycle");
    if (!files.has(parentId)) return fail("missing_base");
    // Check the parent's session identity before its byte prefix, so each defect reports its own reason.
    const parentFirst = parseJsonl(files.get(parentId)).records[0];
    if (parentFirst?.payload?.id !== sessionId) return fail("session_id_mismatch");
    const prefix = checkCodexPrefix(files.get(parentId), base.end_ordinal_exclusive, base.end_byte_offset);
    if (!prefix.ok) return fail(`prefix_${prefix.reason}`);
    visited.add(parentId);
    order.push(parentId);
    current = parentId;
    if (order.length > MAX_CHAIN) return fail("too_deep");
  }
}

export function timestampForFile(date = new Date()) {
  return date.toISOString().replace(/[:.]/g, "-");
}

export function parseCliJson(stdout) {
  const text = stdout.trim();
  try {
    return JSON.parse(text);
  } catch {
    const lines = text.split("\n").filter((l) => l.trim().startsWith("{"));
    for (let i = lines.length - 1; i >= 0; i--) {
      try {
        return JSON.parse(lines[i]);
      } catch {
        // keep scanning backwards for the final JSON object
      }
    }
    return null;
  }
}

/** Parse newline-delimited JSON events from a stream-json run. Non-JSON lines are counted, not returned. */
export function parseEventStream(stdout) {
  const events = [];
  let nonJson = 0;
  for (const line of stdout.split("\n")) {
    if (!line.trim()) continue;
    try {
      events.push(JSON.parse(line));
    } catch {
      nonJson++;
    }
  }
  return { events, nonJson };
}
