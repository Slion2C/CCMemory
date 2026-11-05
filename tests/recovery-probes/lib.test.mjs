// Focused tests for scripts/recovery-probes/lib.mjs.
// Run: node --test --test-reporter=spec tests/recovery-probes/lib.test.mjs

import { test } from "node:test";
import assert from "node:assert/strict";
import {
  canonicalJson,
  checkClaudeClosure,
  checkCodexPrefix,
  commandOk,
  encodeClaudeProjectDir,
  parseJsonl,
  redact,
  resolveCodexChain,
  rewriteClaudeCwd,
  run,
  startRpc,
} from "../../scripts/recovery-probes/lib.mjs";

const rec = (obj) => JSON.stringify(obj) + "\n";

/** Paginated envelope records starting at startOrdinal. */
function paginated(startOrdinal, n, stableId = "s0") {
  const lines = [];
  for (let i = 0; i < n; i++) {
    const payload = i === 0 ? { id: stableId, history_mode: "paginated", cwd: "/w" } : { n: i };
    lines.push(rec({ ordinal: startOrdinal + i, type: i === 0 ? "session_meta" : "event_msg", payload, timestamp: "t" }));
  }
  return lines;
}
const bytesOf = (lines) => Buffer.from(lines.join(""), "utf8");

test("redact removes token-shaped strings and env secret values", () => {
  const saved = process.env.RP_TEST_SECRET_TOKEN;
  process.env.RP_TEST_SECRET_TOKEN = "supersecretvalue123";
  try {
    const out = redact("a supersecretvalue123 b sk-abcdef1234567890 c Bearer xyz.123 d arp_abcdefgh1234");
    for (const leaked of ["supersecretvalue123", "sk-abcdef", "Bearer xyz", "arp_abcdefgh"]) assert.equal(out.includes(leaked), false);
  } finally {
    if (saved === undefined) delete process.env.RP_TEST_SECRET_TOKEN;
    else process.env.RP_TEST_SECRET_TOKEN = saved;
  }
});

test("encodeClaudeProjectDir replaces every non-alphanumeric code point", () => {
  assert.equal(encodeClaudeProjectDir("C:\\Work Dir.v1"), "C--Work-Dir-v1");
  assert.equal(encodeClaudeProjectDir("/home/a_b"), "-home-a-b");
});

test("rewriteClaudeCwd sets every top-level cwd and keeps the rest", () => {
  const src = Buffer.from(rec({ cwd: "/old", type: "user", uuid: "u1", parentUuid: null }) + rec({ type: "x" }));
  const out = parseJsonl(rewriteClaudeCwd(src, "/new").toString("utf8"));
  assert.equal(out.records[0].cwd, "/new");
  assert.equal(out.records[0].uuid, "u1");
  assert.equal("cwd" in out.records[1], false);
});

test("checkClaudeClosure detects a dangling parentUuid", () => {
  assert.equal(checkClaudeClosure([{ uuid: "a", parentUuid: null }, { uuid: "b", parentUuid: "a" }]).ok, true);
  const bad = checkClaudeClosure([{ uuid: "b", parentUuid: "missing" }]);
  assert.equal(bad.ok, false);
  assert.equal(bad.dangling, 1);
  assert.equal(checkClaudeClosure([]).ok, false);
});

test("commandOk rejects timeouts, truncation, spawn errors and non-zero exits", () => {
  const good = { code: 0, timedOut: false, spawnError: null, truncated: { stdout: false } };
  assert.equal(commandOk(good), true);
  assert.equal(commandOk({ ...good, code: 1 }), false);
  assert.equal(commandOk({ ...good, timedOut: true }), false);
  assert.equal(commandOk({ ...good, truncated: { stdout: true } }), false);
  assert.equal(commandOk({ ...good, spawnError: "ENOENT" }), false);
});

test("canonicalJson is independent of key order", () => {
  assert.equal(canonicalJson({ b: 1, a: [{ d: 2, c: 3 }] }), canonicalJson({ a: [{ c: 3, d: 2 }], b: 1 }));
});

test("checkCodexPrefix accepts a paginated prefix that starts at a nonzero ordinal", () => {
  const lines = paginated(4, 6);
  const buf = bytesOf(lines);
  const off = Buffer.byteLength(lines.slice(0, 3).join(""), "utf8");
  const res = checkCodexPrefix(buf, 7, off);
  assert.equal(res.ok, true);
  assert.equal(res.firstOrdinal, 4);
  assert.equal(res.lastOrdinal, 6);
});

test("checkCodexPrefix rejects ordinal gaps, a wrong end ordinal, and bad offsets", () => {
  const lines = paginated(0, 5);
  const buf = bytesOf(lines);
  const off = Buffer.byteLength(lines.slice(0, 3).join(""), "utf8");
  assert.equal(checkCodexPrefix(buf, 3, off).ok, true);
  assert.equal(checkCodexPrefix(buf, 4, off).reason, "ordinal_mismatch");
  assert.equal(checkCodexPrefix(buf, 3, off + 1).reason, "not_line_boundary");
  assert.equal(checkCodexPrefix(buf, 3, buf.length + 10).reason, "offset_past_eof");
  assert.equal(checkCodexPrefix(buf, 3, 0).reason, "offset_invalid");

  const gapped = bytesOf([rec({ ordinal: 0, type: "a" }), rec({ ordinal: 2, type: "b" })]);
  const gapOff = gapped.length;
  assert.equal(checkCodexPrefix(gapped, 2, gapOff).reason, "ordinal_gap");
  const legacy = bytesOf([rec({ type: "a" })]);
  assert.equal(checkCodexPrefix(legacy, 1, legacy.length).reason, "ordinal_missing");
});

/** Build a valid two-file chain: parent records 0..n-1, child starts at n and inherits the whole parent. */
function twoFileChain(stableId = "s0") {
  const parent = paginated(0, 4, stableId);
  const parentBuf = bytesOf(parent);
  const childMeta = JSON.parse(paginated(4, 1, stableId)[0]);
  childMeta.payload.history_mode = "paginated";
  childMeta.payload.history_base = { thread_id: "parent-rollout", end_ordinal_exclusive: 4, end_byte_offset: parentBuf.length };
  const child = bytesOf([rec(childMeta), rec({ ordinal: 5, type: "event_msg", payload: { n: 1 }, timestamp: "t" })]);
  return { parentBuf, child };
}

test("resolveCodexChain accepts a valid paginated chain whose base starts at a nonzero ordinal", () => {
  const { parentBuf, child } = twoFileChain();
  const res = resolveCodexChain(new Map([["parent-rollout", parentBuf], ["child-rollout", child]]), "child-rollout");
  assert.equal(res.ok, true);
  assert.deepEqual(res.order, ["child-rollout", "parent-rollout"]);
});

test("resolveCodexChain rejects invalid JSONL and empty files instead of reading records[0]", () => {
  const { parentBuf, child } = twoFileChain();
  const garbage = Buffer.concat([child, Buffer.from("not json\n")]);
  assert.equal(resolveCodexChain(new Map([["parent-rollout", parentBuf], ["child-rollout", garbage]]), "child-rollout").reason, "invalid_jsonl");
  assert.equal(resolveCodexChain(new Map([["child-rollout", Buffer.alloc(0)]]), "child-rollout").reason, "empty_file");
});

test("resolveCodexChain rejects a main file whose first record is not session_meta", () => {
  const noMeta = bytesOf(paginated(0, 3).slice(1));
  assert.equal(resolveCodexChain(new Map([["main", noMeta]]), "main").reason, "invalid_session_meta");
});

test("resolveCodexChain rejects a base without paginated history_mode", () => {
  const { parentBuf, child } = twoFileChain();
  const legacy = child.toString("utf8").replace('"history_mode":"paginated",', "");
  assert.equal(resolveCodexChain(new Map([["parent-rollout", parentBuf], ["child-rollout", Buffer.from(legacy)]]), "child-rollout").reason, "history_mode_not_paginated");
});

test("resolveCodexChain rejects a session id mismatch between chain members", () => {
  const { parentBuf } = twoFileChain("other-session");
  const { child } = twoFileChain("s0");
  assert.equal(resolveCodexChain(new Map([["parent-rollout", parentBuf], ["child-rollout", child]]), "child-rollout").reason, "session_id_mismatch");
});

test("resolveCodexChain reports a missing base", () => {
  const { child } = twoFileChain();
  assert.equal(resolveCodexChain(new Map([["child-rollout", child]]), "child-rollout").reason, "missing_base");
});

test("resolveCodexChain reports a cycle as cycle, with a valid prefix at each step", () => {
  // X and Y reference each other. The offsets are iterated to a fixed point so that
  // the cycle is the only defect. The prefix at each step is valid.
  const S = "s0";
  const mk = (id, base, off) => {
    const meta = JSON.parse(paginated(0, 1, S)[0]);
    meta.payload.history_base = { thread_id: base, end_ordinal_exclusive: 1, end_byte_offset: off };
    return [rec(meta), ...paginated(1, 1, S).slice(1)];
  };
  let xo = 1;
  let yo = 1;
  let x;
  let y;
  for (let i = 0; i < 10; i++) {
    x = mk("X", "Y", xo);
    y = mk("Y", "X", yo);
    xo = Buffer.byteLength(y[0], "utf8");
    yo = Buffer.byteLength(x[0], "utf8");
  }
  const files = new Map([["X", bytesOf(x)], ["Y", bytesOf(y)]]);
  assert.equal(checkCodexPrefix(files.get("Y"), 1, xo).ok, true);
  assert.equal(resolveCodexChain(files, "X").reason, "cycle");
});

test("startRpc exchanges JSON-RPC with a child and times out a silent request", async () => {
  const echo = `
    const rl = require("node:readline").createInterface({ input: process.stdin });
    rl.on("line", (line) => {
      const m = JSON.parse(line);
      if (m.method === "slow") return;
      process.stdout.write(JSON.stringify({ id: m.id, result: { echoed: m.method } }) + "\\n");
    });`;
  const client = startRpc(process.execPath, ["-e", echo]);
  try {
    const ok = await client.request("ping", {}, 5000);
    assert.equal(ok.result.echoed, "ping");
    const silent = await client.request("slow", {}, 300);
    assert.equal(silent.timedOut, true);
  } finally {
    client.close();
  }
});

test("run enforces its timeout and kills the child", async () => {
  const started = Date.now();
  const res = await run(process.execPath, ["-e", "setTimeout(() => {}, 60000)"], { timeoutMs: 800 });
  assert.equal(res.timedOut, true);
  assert.ok(Date.now() - started < 15_000);
});

test("run caps captured output and reports truncation", async () => {
  const res = await run(process.execPath, ["-e", "process.stdout.write('x'.repeat(5000))"], { capBytes: 100 });
  assert.equal(res.stdout.length, 100);
  assert.equal(res.truncated.stdout, true);
});
