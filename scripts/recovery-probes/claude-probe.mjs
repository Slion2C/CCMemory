#!/usr/bin/env node
// Claude Code native recovery probe, pinned to Claude Code 2.1.317.
//
// Profiles (--profile basic|tooluse|both, default basic):
//
//   basic    Real CLI writes the main transcript (`claude -p --session-id`).
//            Companions, file-history, session-env, shell snapshots and the
//            unrelated project are FIXTURES written by this script and are
//            labelled "fixture" in the evidence. They are not CLI output.
//
//   tooluse  Real CLI runs a prompt that uses Read, Write and a subagent tool
//            (stream-json). Only files the CLI actually wrote are used. A group
//            with no real files is "not_generated" and gets no variant.
//            Nothing is synthesized for it.
//
// Offline (default): fixtures only, no CLI call, decoder checks only.
// --live: the pinned version and login must pass (exit code, timeout and
// truncation checked, not only parsed fields). Then each variant runs
// `claude -p --resume <id>` in a separate target home with a different cwd.
// A variant passes only if: exit 0 with no timeout, JSON result success with
// the same session_id, the transcript at the expected target path grew, and the
// grown records include a user marker followed by a completed assistant record
// (message.stop_reason set) with the same session_id.
//
// Usage:
//   node scripts/recovery-probes/claude-probe.mjs
//   node scripts/recovery-probes/claude-probe.mjs --live --profile both --claude-bin <path>\claude.exe
// Options: --out <dir>, --model <alias> (default haiku), --timeout-ms <n> (default 180000),
//          --only <id,id>, --keep (keep temp homes).
//
// Temp homes are removed unless --keep is given. A source home is never a target.

import { randomUUID } from "node:crypto";
import { existsSync } from "node:fs";
import { mkdir, mkdtemp, readFile, readdir, rm, writeFile } from "node:fs/promises";
import { arch, platform, release, tmpdir } from "node:os";
import { basename, dirname, join, relative, sep } from "node:path";
import {
  CLAUDE_PARENT_ENV,
  checkClaudeClosure,
  childEnv,
  commandOk,
  encodeClaudeProjectDir,
  listTree,
  parseCliJson,
  parseEventStream,
  parseJsonl,
  redact,
  rewriteClaudeCwd,
  run,
  sha256,
  sha256File,
  timestampForFile,
} from "./lib.mjs";

const PINNED_VERSION = "2.1.317";
const GEN_PROMPT = "SYNTH-GEN-MARKER: reply with the single word ONE.";
const TOOL_PROMPT =
  "SYNTH-TOOL-MARKER: Use the Write tool to create notes.txt in the current directory containing exactly SYNTH-FILE. " +
  "Then use the Read tool to read notes.txt. Then use the Task tool to start one subagent that replies with the word SUB. " +
  "Finally reply with the single word DONE.";
const RESUME_MARKER = "SYNTH-RESUME-MARKER-7f3a";
const RESUME_PROMPT = `${RESUME_MARKER}: reply with the single word TWO.`;
const TOOL_ALLOWED = "--allowedTools=Read,Write,Edit,Task,Agent";
// --allowedTools alone did not stop a PowerShell call in the first tool run, so shell and web tools are denied explicitly.
const TOOL_DENIED = "--disallowedTools=Bash,PowerShell,WebFetch,WebSearch";
const GROUP_ORDER = ["main", "companion", "file-history", "session-env", "shell-snapshots", "unrelated-project", "history"];

// Basic profile: variants run against fixture companions. Native is attempted for every variant.
const BASIC_VARIANTS = [
  { id: "full", omit: [], note: "control: every group" },
  { id: "main-only", omit: GROUP_ORDER.filter((g) => g !== "main"), note: "main transcript only" },
  { id: "omit-companion", omit: ["companion"], note: "withhold subagents and tool-results (fixture)" },
  { id: "omit-file-history", omit: ["file-history"], note: "withhold file-history/<id> (fixture)" },
  { id: "omit-session-env", omit: ["session-env"], note: "withhold session-env/<id> (fixture)" },
  { id: "omit-shell-snapshots", omit: ["shell-snapshots"], note: "withhold shell-snapshots (fixture)" },
  { id: "omit-unrelated-project", omit: ["unrelated-project"], note: "withhold another project's transcript (fixture)" },
  { id: "omit-home-history", omit: ["history"], note: "withhold home-level history.jsonl (fixture)" },
  { id: "omit-main", omit: ["main"], note: "withhold the main transcript", negative: true },
  { id: "wrong-project-dir", omit: [], placement: "source-encoding", note: "main placed under the source cwd encoding", negative: true },
];

function parseArgs(argv) {
  const opts = {
    live: false,
    keep: false,
    profile: "basic",
    model: "haiku",
    timeoutMs: 180_000,
    out: null,
    only: null,
    claudeBin: process.env.AGENTREPO_PROBE_CLAUDE_BIN ?? null,
  };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === "--live") opts.live = true;
    else if (arg === "--keep") opts.keep = true;
    else if (arg === "--profile") opts.profile = argv[++i];
    else if (arg === "--claude-bin") opts.claudeBin = argv[++i];
    else if (arg === "--out") opts.out = argv[++i];
    else if (arg === "--model") opts.model = argv[++i];
    else if (arg === "--timeout-ms") opts.timeoutMs = Number(argv[++i]);
    else if (arg === "--only") opts.only = argv[++i].split(",");
    else throw new Error(`unknown argument: ${arg}`);
  }
  if (!["basic", "tooluse", "both"].includes(opts.profile)) throw new Error(`unknown profile: ${opts.profile}`);
  return opts;
}

function syntheticRecords(sessionId, cwd, tag) {
  const base = { sessionId, cwd, version: PINNED_VERSION, userType: "external", isSidechain: false, entrypoint: "cli" };
  const ts = "2026-11-03T10:00:00.000Z";
  const u1 = randomUUID();
  const a1 = randomUUID();
  const u2 = randomUUID();
  const a2 = randomUUID();
  return (
    [
      { ...base, parentUuid: null, type: "user", message: { role: "user", content: `${tag}-USER-1` }, uuid: u1, timestamp: ts },
      { ...base, parentUuid: u1, type: "assistant", message: { role: "assistant", content: [{ type: "text", text: `${tag}-ASSISTANT-1` }] }, uuid: a1, timestamp: ts },
      { ...base, parentUuid: a1, type: "user", message: { role: "user", content: `${tag}-USER-2` }, uuid: u2, timestamp: ts },
      { ...base, parentUuid: u2, type: "assistant", message: { role: "assistant", content: [{ type: "text", text: `${tag}-ASSISTANT-2` }] }, uuid: a2, timestamp: ts },
    ]
      .map((r) => JSON.stringify(r))
      .join("\n") + "\n"
  );
}

async function writeUnder(home, rel, content) {
  const dest = join(home, rel);
  await mkdir(dirname(dest), { recursive: true });
  await writeFile(dest, content);
}

/** Relative paths of every file under home/dirRel. Empty if the directory is absent. */
async function listFilesRel(home, dirRel) {
  const start = join(home, dirRel);
  if (!existsSync(start)) return [];
  const out = [];
  async function walk(dir) {
    for (const entry of await readdir(dir, { withFileTypes: true })) {
      const full = join(dir, entry.name);
      if (entry.isDirectory()) await walk(full);
      else if (entry.isFile()) out.push(relative(home, full).split(sep).join("/"));
    }
  }
  await walk(start);
  return out.sort();
}

async function findProjectDirs(home, sessionId) {
  const projects = join(home, "projects");
  if (!existsSync(projects)) return [];
  const hits = [];
  for (const entry of await readdir(projects, { withFileTypes: true })) {
    if (entry.isDirectory() && existsSync(join(projects, entry.name, `${sessionId}.jsonl`))) hits.push(entry.name);
  }
  return hits;
}

/** Size of every projects/<dir>/<sessionId>.jsonl under a home, keyed by home-relative path. */
async function transcriptSizes(home, sessionId) {
  const out = {};
  for (const dir of await findProjectDirs(home, sessionId)) {
    const rel = `projects/${dir}/${sessionId}.jsonl`;
    out[rel] = (await readFile(join(home, rel))).length;
  }
  return out;
}

/** Gate: pinned version and inherited login. Exit code, timeout and truncation are all checked. Never reads credential files. */
async function liveGate(opts, root) {
  const base = { status: null, version: null, binarySha256: null, auth: { status: "not_checked", method: null } };
  if (!opts.claudeBin || !existsSync(opts.claudeBin)) return { ...base, status: "blocked_cli_missing" };
  base.binarySha256 = await sha256File(opts.claudeBin);
  const env = childEnv(CLAUDE_PARENT_ENV, { CLAUDE_CONFIG_DIR: join(root, "gate-home") });
  await mkdir(join(root, "gate-home"), { recursive: true });
  const ver = await run(opts.claudeBin, ["--version"], { env, timeoutMs: 30_000, cwd: root });
  if (!commandOk(ver)) return { ...base, status: "blocked_version_check_failed" };
  const version = ver.stdout.trim().split(/\s+/)[0] ?? null;
  base.version = version;
  if (version !== PINNED_VERSION) return { ...base, status: "blocked_version" };
  const st = await run(opts.claudeBin, ["auth", "status"], { env, timeoutMs: 30_000, cwd: root });
  if (!commandOk(st)) return { ...base, status: "blocked_auth_check_failed" };
  const parsed = parseCliJson(st.stdout);
  const method = typeof parsed?.authMethod === "string" ? parsed.authMethod.split(":")[0] : null;
  if (parsed?.loggedIn === true) return { ...base, status: "ok", auth: { status: "logged_in", method } };
  return { ...base, status: "blocked_auth", auth: { status: "not_logged_in", method: null } };
}

/** Fixture groups for the basic profile. Companion, file-history, session-env, shell, unrelated and history are fixtures. */
async function writeFixtureGroups({ srcHome, sessionId, encWork, otherId, encOther, srcCwd, otherCwd, mainIsReal }) {
  if (!mainIsReal) await writeUnder(srcHome, `projects/${encWork}/${sessionId}.jsonl`, syntheticRecords(sessionId, srcCwd, "SYNTH-SRC"));
  const companionRels = [
    `projects/${encWork}/${sessionId}/subagents/agent-synth.jsonl`,
    `projects/${encWork}/${sessionId}/subagents/agent-synth.meta.json`,
    `projects/${encWork}/${sessionId}/tool-results/tr-synth.txt`,
  ];
  for (const rel of companionRels) {
    const content = rel.endsWith(".jsonl") ? syntheticRecords(sessionId, srcCwd, "SYNTH-COMP") : `synthetic ${rel.split("/").pop()}\n`;
    await writeUnder(srcHome, rel, content);
  }
  const fixtureRels = {
    "file-history": [`file-history/${sessionId}/synth-0001@v1`],
    "session-env": [`session-env/${sessionId}/synthetic.txt`],
    "shell-snapshots": [`shell-snapshots/snapshot-synth-${sessionId}.sh`],
    "unrelated-project": [`projects/${encOther}/${otherId}.jsonl`],
    history: ["history.jsonl"],
  };
  await writeUnder(srcHome, fixtureRels["unrelated-project"][0], syntheticRecords(otherId, otherCwd, "SYNTH-OTHER"));
  for (const g of ["file-history", "session-env", "shell-snapshots", "history"]) {
    for (const rel of fixtureRels[g]) await writeUnder(srcHome, rel, `synthetic ${g} fixture\n`);
  }
  return {
    main: [`projects/${encWork}/${sessionId}.jsonl`],
    companion: companionRels,
    ...fixtureRels,
  };
}

/** Groups built from files the CLI actually wrote. unrelated-project is never generated by this profile. */
async function realGroups(home, sessionId, encWork) {
  const mainRel = `projects/${encWork}/${sessionId}.jsonl`;
  return {
    main: existsSync(join(home, mainRel)) ? [mainRel] : [],
    companion: await listFilesRel(home, `projects/${encWork}/${sessionId}`),
    "file-history": await listFilesRel(home, `file-history/${sessionId}`),
    "session-env": await listFilesRel(home, `session-env/${sessionId}`),
    "shell-snapshots": await listFilesRel(home, "shell-snapshots"),
    "unrelated-project": [],
    history: existsSync(join(home, "history.jsonl")) ? ["history.jsonl"] : [],
  };
}

/** Summarize tool use from stream-json events. Records names and counts only, not content. */
function toolEvidenceFrom(stdout, sessionId) {
  const { events, nonJson } = parseEventStream(stdout);
  const toolUse = {};
  let toolResults = 0;
  for (const e of events) {
    const blocks = Array.isArray(e.message?.content) ? e.message.content : [];
    for (const b of blocks) {
      if (b.type === "tool_use") toolUse[b.name] = (toolUse[b.name] ?? 0) + 1;
      if (b.type === "tool_result") toolResults++;
    }
  }
  const result = events.find((e) => e.type === "result");
  const writeRead = (toolUse.Write ?? 0) >= 1 && (toolUse.Read ?? 0) >= 1 && toolResults >= 1;
  const subagentTool = (toolUse.Task ?? 0) + (toolUse.Agent ?? 0);
  return {
    toolUseCounts: toolUse,
    toolResultCount: toolResults,
    resultSubtype: result?.subtype ?? null,
    resultIsError: result?.is_error ?? null,
    resultSessionIdMatched: result?.session_id === sessionId,
    nonJsonLines: nonJson,
    writeReadWithResult: writeRead,
    subagentToolUses: subagentTool,
    accepted: writeRead && result?.subtype === "success" && result?.is_error === false && result?.session_id === sessionId,
  };
}

/**
 * Generate the basic or tooluse source. Returns { ok, reason, generation, toolEvidence, encWork }.
 * If the CLI does not produce a usable main transcript, ok is false and the caller must stop.
 */
async function generateSource({ profile, opts, sessionId, srcHome, srcCwd }) {
  const env = childEnv(CLAUDE_PARENT_ENV, { CLAUDE_CONFIG_DIR: srcHome });
  if (profile === "basic") {
    const gen = await run(opts.claudeBin, ["-p", "--session-id", sessionId, "--model", opts.model, "--output-format", "json", GEN_PROMPT], { cwd: srcCwd, env, timeoutMs: opts.timeoutMs });
    const json = parseCliJson(gen.stdout);
    const dirs = await findProjectDirs(srcHome, sessionId);
    const generation = {
      exitCode: gen.code,
      timedOut: gen.timedOut,
      truncated: gen.truncated.stdout,
      subtype: json?.subtype ?? null,
      isError: json?.is_error ?? null,
      sessionIdMatched: json?.session_id === sessionId,
      projectDirCount: dirs.length,
      encodingMatchesRule: dirs[0] === encodeClaudeProjectDir(srcCwd),
    };
    const ok = commandOk(gen) && generation.subtype === "success" && generation.isError === false && generation.sessionIdMatched && dirs.length === 1;
    return { ok, reason: ok ? null : "generation_failed", generation, toolEvidence: null, encWork: dirs[0] ?? null };
  }
  const gen = await run(opts.claudeBin, ["-p", TOOL_PROMPT, "--session-id", sessionId, "--model", opts.model, "--output-format", "stream-json", "--verbose", "--permission-mode", "acceptEdits", TOOL_ALLOWED, TOOL_DENIED], {
    cwd: srcCwd,
    env,
    timeoutMs: opts.timeoutMs,
    capBytes: 4 * 1024 * 1024,
  });
  const dirs = await findProjectDirs(srcHome, sessionId);
  const toolEvidence = toolEvidenceFrom(gen.stdout, sessionId);
  const generation = { exitCode: gen.code, timedOut: gen.timedOut, truncated: gen.truncated.stdout, projectDirCount: dirs.length };
  const ok = commandOk(gen) && dirs.length === 1;
  return { ok, reason: ok ? null : "generation_failed", generation, toolEvidence, encWork: dirs[0] ?? null };
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  const runId = `claude-${timestampForFile()}`;
  const outDir = opts.out ?? join(tmpdir(), "recovery-probe-evidence", runId);
  await mkdir(outDir, { recursive: true });
  const root = await mkdtemp(join(tmpdir(), "rp-claude-"));
  const profiles = opts.profile === "both" ? ["basic", "tooluse"] : [opts.profile];

  const evidence = {
    schema: "recovery-probe/claude/2",
    runId,
    mode: opts.live ? "live" : "offline",
    generatedAt: new Date().toISOString(),
    os: { platform: platform(), release: release(), arch: arch() },
    cli: { pinned: PINNED_VERSION, binary: opts.claudeBin ? basename(opts.claudeBin) : null, binarySha256: null, reported: null },
    auth: { status: "not_checked", method: null },
    liveGate: null,
    model: opts.model,
    profiles: {},
  };

  try {
    const gate = opts.live ? await liveGate(opts, root) : { status: "not_requested", version: null, binarySha256: null, auth: { status: "not_checked", method: null } };
    evidence.liveGate = gate.status;
    evidence.cli.reported = gate.version;
    evidence.cli.binarySha256 = gate.binarySha256;
    evidence.auth = gate.auth;
    const liveOk = gate.status === "ok";
    const nativeBlocked = liveOk ? null : gate.status === "not_requested" ? "not_run_offline" : gate.status;

    for (const profile of profiles) {
      evidence.profiles[profile] = await runProfile({ profile, opts, root, liveOk, nativeBlocked });
    }

    const text = redact(JSON.stringify(evidence, null, 2));
    const evidencePath = join(outDir, `${runId}.json`);
    await writeFile(evidencePath, text + "\n");
    console.log(`evidence: ${evidencePath}`);
    console.log(`mode=${evidence.mode} liveGate=${evidence.liveGate}`);
    for (const [name, p] of Object.entries(evidence.profiles)) {
      console.log(`-- profile ${name}: status=${p.status} sourceTreeUnchanged=${p.sourceTreeUnchanged}`);
      for (const v of p.variants) {
        console.log(
          `${v.id.padEnd(28)} readable=${v.readable.ok} history=${v.history.ok} native=${v.native_resume.status} newTurn=${v.new_turn.status} outcome=${v.outcome}`,
        );
      }
    }
  } finally {
    if (!opts.keep) await rm(root, { recursive: true, force: true });
    else console.log(`kept temp root: ${root}`);
  }
}

async function runProfile({ profile, opts, root, liveOk, nativeBlocked }) {
  const result = { profile, status: "ok", provenance: null, generation: null, toolEvidence: null, groups: null, sourceTreeUnchanged: null, variants: [] };
  const sessionId = randomUUID();
  const otherId = randomUUID();
  const srcHome = join(root, profile, "source-home");
  const srcCwd = join(root, profile, profile === "tooluse" ? "src/Tool Work.v1" : "src/Source Work.v1");
  const otherCwd = join(root, profile, "src/Other Project");
  for (const d of [srcHome, srcCwd, otherCwd]) await mkdir(d, { recursive: true });

  if (profile === "tooluse" && !liveOk) {
    // This profile only means something with the real CLI. Offline it is not run.
    result.status = nativeBlocked;
    result.provenance = "real_cli_required";
    return result;
  }

  let encWork = encodeClaudeProjectDir(srcCwd);
  let groups;
  if (profile === "basic") {
    result.provenance = liveOk ? "main=real_cli; companions, file-history, session-env, shell, unrelated, history=fixture" : "fixture_only";
    if (liveOk) {
      const gen = await generateSource({ profile, opts, sessionId, srcHome, srcCwd });
      result.generation = gen.generation;
      if (!gen.ok) {
        result.status = "blocked_source_generation";
        return result;
      }
      encWork = gen.encWork;
      result.generation.encodingMatchesRule = gen.generation.encodingMatchesRule;
    }
    groups = await writeFixtureGroups({
      srcHome,
      sessionId,
      encWork,
      otherId,
      encOther: encodeClaudeProjectDir(otherCwd),
      srcCwd,
      otherCwd,
      mainIsReal: liveOk,
    });
  } else {
    result.provenance = "real_cli_only; no fixtures";
    const gen = await generateSource({ profile, opts, sessionId, srcHome, srcCwd });
    result.generation = gen.generation;
    result.toolEvidence = gen.toolEvidence;
    if (!gen.ok) {
      result.status = "blocked_source_generation";
      return result;
    }
    encWork = gen.encWork;
    groups = await realGroups(srcHome, sessionId, encWork);
  }

  // Provenance per group. A group with no files is not_generated and is never claimed.
  const sourceFiles = [];
  result.groups = {};
  for (const g of GROUP_ORDER) {
    const rels = groups[g] ?? [];
    const provenance = rels.length === 0 ? "not_generated" : profile === "basic" && g !== "main" ? "fixture" : g === "main" && profile === "basic" && !liveOk ? "fixture" : "real_cli";
    result.groups[g] = { provenance, files: rels.length };
    for (const rel of rels) sourceFiles.push({ group: g, rel, buf: await readFile(join(srcHome, rel)) });
  }
  if (profile === "tooluse" && result.toolEvidence && !result.toolEvidence.accepted) {
    // Tool evidence is the basis for the companion claim. Without it, the companion groups are not claimed.
    for (const g of ["companion", "file-history", "session-env", "shell-snapshots"]) {
      if (result.groups[g].files > 0) result.groups[g].provenance = "real_cli_unclaimed_tool_evidence_missing";
    }
  }

  const srcTreeBefore = await listTree(srcHome);
  const variants = profile === "basic" ? BASIC_VARIANTS : toolVariants(groups);
  const selected = opts.only ? variants.filter((v) => opts.only.includes(v.id)) : variants;
  for (const variant of selected) {
    result.variants.push(await runVariant({ variant, root: join(root, profile), sourceFiles, sessionId, encWork, srcCwd, opts, liveOk, nativeBlocked }));
  }
  const srcTreeAfter = await listTree(srcHome);
  result.sourceTreeUnchanged = JSON.stringify(srcTreeBefore) === JSON.stringify(srcTreeAfter);
  result.summary = summarize(result.variants);
  return result;
}

/** Tooluse variants: only groups with real files get a variant. */
function toolVariants(groups) {
  const present = GROUP_ORDER.filter((g) => (groups[g] ?? []).length > 0);
  const variants = [{ id: "tool-full", omit: [], note: "every real group" }];
  variants.push({ id: "tool-main-only", omit: present.filter((g) => g !== "main"), note: "main transcript only" });
  for (const g of present.filter((x) => x !== "main")) variants.push({ id: `tool-omit-${g}`, omit: [g], note: `withhold real ${g} files` });
  return variants;
}

async function runVariant({ variant, root, sourceFiles, sessionId, encWork, srcCwd, opts, liveOk, nativeBlocked }) {
  const vr = join(root, "variants", variant.id);
  const home = join(vr, "home");
  const cwd = join(vr, "Target Work.v2");
  await mkdir(home, { recursive: true });
  await mkdir(cwd, { recursive: true });
  const tgtEnc = variant.placement === "source-encoding" ? encodeClaudeProjectDir(srcCwd) : encodeClaudeProjectDir(cwd);

  const placed = [];
  for (const f of sourceFiles) {
    if (variant.omit.includes(f.group)) continue;
    let rel = f.rel;
    if (f.group === "main" || f.group === "companion") rel = rel.replace(`projects/${encWork}/`, `projects/${tgtEnc}/`);
    let buf = f.buf;
    if ((f.group === "main" || f.group === "companion") && rel.endsWith(".jsonl")) buf = rewriteClaudeCwd(f.buf, cwd);
    await writeUnder(home, rel, buf);
    placed.push({ group: f.group, rel, size: buf.length, sha256: sha256(buf) });
  }

  // Readable: every placed file reads back, and the main transcript parses as JSONL.
  const mainPlaced = placed.find((p) => p.group === "main");
  let readable = { ok: false, reason: null };
  let history = { ok: false, records: 0, dangling: null };
  let mainRecords = [];
  if (!mainPlaced) {
    readable.reason = "main_omitted";
  } else {
    let allReadable = true;
    for (const p of placed) {
      try {
        await readFile(join(home, p.rel));
      } catch {
        allReadable = false;
      }
    }
    const parsed = parseJsonl(await readFile(join(home, mainPlaced.rel)));
    mainRecords = parsed.records;
    readable = { ok: allReadable && parsed.ok, reason: allReadable ? (parsed.ok ? null : parsed.error) : "placed_file_unreadable" };
    if (readable.ok) {
      const closure = checkClaudeClosure(mainRecords);
      history = { ok: closure.ok, records: closure.records, dangling: closure.dangling };
    }
  }
  const companionReferencedByMain = mainRecords.some((r) => {
    const s = JSON.stringify(r);
    return s.includes("tool-results/") || s.includes("subagents/");
  });

  let native = { status: nativeBlocked };
  let newTurn = { status: nativeBlocked };
  if (liveOk) {
    // Native is always attempted, including for omit-main, so the CLI's own answer is recorded.
    const transcript = join(home, "projects", encodeClaudeProjectDir(cwd), `${sessionId}.jsonl`);
    const before = existsSync(transcript) ? (await readFile(transcript)).length : 0;
    const sizesBefore = await transcriptSizes(home, sessionId);
    const res = await run(opts.claudeBin, ["-p", "--resume", sessionId, "--model", opts.model, "--output-format", "json", RESUME_PROMPT], {
      cwd,
      env: childEnv(CLAUDE_PARENT_ENV, { CLAUDE_CONFIG_DIR: home }),
      timeoutMs: opts.timeoutMs,
    });
    const json = parseCliJson(res.stdout);
    const sessionMatched = json?.session_id === sessionId;
    native = {
      status: commandOk(res) && json?.is_error === false && json?.subtype === "success" && sessionMatched ? "passed" : "failed",
      exitCode: res.code,
      timedOut: res.timedOut,
      truncated: res.truncated.stdout,
      subtype: json?.subtype ?? null,
      isError: json?.is_error ?? null,
      sessionIdMatched: sessionMatched,
      durationMs: res.durationMs,
      spawnError: res.spawnError,
    };

    const afterBuf = existsSync(transcript) ? await readFile(transcript) : Buffer.alloc(0);
    const grown = afterBuf.length > before;
    const newRecs = parseJsonl(afterBuf.subarray(before)).records;
    const markerIdx = newRecs.findIndex((r) => r.type === "user" && JSON.stringify(r).includes(RESUME_MARKER));
    const completedIdx = newRecs.findIndex((r, i) => i > markerIdx && markerIdx >= 0 && r.type === "assistant" && r.sessionId === sessionId && r.message?.stop_reason != null);
    const sizesAfter = await transcriptSizes(home, sessionId);
    const grownPaths = Object.keys(sizesAfter).filter((k) => sizesAfter[k] > (sizesBefore[k] ?? 0));
    const expectedPath = `projects/${encodeClaudeProjectDir(cwd)}/${sessionId}.jsonl`;
    const stopReasons = {};
    for (const r of newRecs) if (r.type === "assistant") stopReasons[String(r.message?.stop_reason)] = (stopReasons[String(r.message?.stop_reason)] ?? 0) + 1;
    newTurn = {
      status: native.status === "passed" && grown && grownPaths.includes(expectedPath) && markerIdx >= 0 && completedIdx > markerIdx ? "passed" : "failed",
      bytesBefore: before,
      bytesAfter: afterBuf.length,
      newRecords: newRecs.length,
      userMarkerRecord: markerIdx >= 0,
      completedAssistantAfterMarker: completedIdx > markerIdx,
      assistantStopReasons: stopReasons,
      grownPaths,
      expectedPath,
    };
  }

  const outcome = outcomeFor({ readable, history, native, newTurn, liveOk });
  return {
    id: variant.id,
    note: variant.note,
    expectation: variant.negative ? "expected-to-fail" : "expected-to-pass",
    omitted: variant.omit,
    placed,
    readable,
    history,
    companionReferencedByMain,
    native_resume: native,
    new_turn: newTurn,
    outcome,
  };
}

function outcomeFor({ readable, history, native, newTurn, liveOk }) {
  if (!liveOk) {
    if (!readable.ok) return "unreadable";
    return history.ok ? "readable_and_history_only" : "history_incomplete";
  }
  if (native.status !== "passed") return readable.ok ? "native_resume_failed" : "unreadable_native_resume_failed";
  if (newTurn.status !== "passed") return "no_new_turn";
  return "resume_and_new_turn_verified";
}

function summarize(variants) {
  const counts = {};
  for (const v of variants) counts[v.outcome] = (counts[v.outcome] ?? 0) + 1;
  return { variantCount: variants.length, outcomes: counts };
}

main().catch((err) => {
  console.error(`claude-probe failed: ${redact(err.stack ?? String(err))}`);
  process.exitCode = 1;
});
