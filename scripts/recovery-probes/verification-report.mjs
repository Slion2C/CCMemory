#!/usr/bin/env node
// Offline diagnostic contracts only: no executor authentication and no recovery authority.
import { randomBytes } from "node:crypto";
import { open, writeFile } from "node:fs/promises";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";
import { canonicalJson, sha256 } from "./lib.mjs";

const CAP = 256 * 1024;
const HASH = /^[a-f0-9]{64}$/;
const ID = /^[A-Za-z0-9_.:-]{1,128}$/;
const exact = (a, b) => canonicalJson(a) === canonicalJson(b);
const fail = (code) => { throw new Error(code); };

export function validateBinding(binding) {
  if (!binding || !["claude", "codex"].includes(binding.agent)) fail("invalid_agent");
  for (const name of ["manifestSHA256", "nativeCutSHA256", "codeManifestSHA256", "codeBundleSHA256", "agentBinarySHA256"]) {
    if (!HASH.test(binding[name] ?? "")) fail(`invalid_${name}`);
  }
  const oidPattern = binding.codeObjectFormat === "sha1" ? /^[a-f0-9]{40}$/ : binding.codeObjectFormat === "sha256" ? HASH : null;
  if (!oidPattern?.test(binding.codeTreeOID ?? "")) fail("invalid_code_tree_oid");
  if (!ID.test(binding.nativeSessionID ?? "")) fail("invalid_native_session_id");
  if (!HASH.test(binding.covers?.hash ?? "")) fail("invalid_covers_hash");
  for (const n of [binding.nativeCutOffset, binding.covers?.offset, binding.covers?.records, binding.expectedTurns]) {
    if (!Number.isSafeInteger(n) || n < 0) fail("invalid_count");
  }
  if (!ID.test(binding.rulesVersion ?? "") || !ID.test(binding.agentVersion ?? "")) fail("invalid_version");
  // Whitelist the contract; extra fields cannot silently participate in an apparent match.
  const keys = ["agent", "agentVersion", "agentBinarySHA256", "manifestSHA256", "nativeCutSHA256", "nativeCutOffset", "covers", "codeManifestSHA256", "codeBundleSHA256", "codeTreeOID", "codeObjectFormat", "nativeSessionID", "rulesVersion", "expectedTurns"];
  if (!exact(Object.keys(binding).sort(), keys.sort()) || !exact(Object.keys(binding.covers).sort(), ["hash", "offset", "records"])) fail("unexpected_binding_fields");
  return sha256(canonicalJson(binding));
}

function validateRuntime(runtime) {
  if (!runtime || !ID.test(runtime.deviceId ?? "") || !ID.test(runtime.runtimeId ?? "") || !ID.test(runtime.machineId ?? "") || !Number.isSafeInteger(runtime.generation) || runtime.generation <= 0) fail("invalid_target_runtime");
  if (!exact(Object.keys(runtime).sort(), ["deviceId", "generation", "machineId", "runtimeId"])) fail("unexpected_runtime_fields");
}

export function createTask(input, now = new Date()) {
  const packageHash = validateBinding(input.binding);
  validateRuntime(input.targetRuntime);
  if (!ID.test(input.assignedVerifier ?? "")) fail("invalid_verifier");
  const ttl = input.ttlSeconds ?? 600;
  if (!Number.isSafeInteger(ttl) || ttl < 1 || ttl > 3600) fail("invalid_deadline");
  return {
    version: 1, source: "offline-local", adminAuthorized: false,
    id: randomBytes(16).toString("hex"), nonce: randomBytes(32).toString("hex"),
    createdAt: now.toISOString(), expiresAt: new Date(now.getTime() + ttl * 1000).toISOString(),
    assignedVerifier: input.assignedVerifier, targetRuntime: input.targetRuntime,
    binding: input.binding, packageHash, state: "pending", productionAuthorized: false,
  };
}

export function validateReport(task, observation, now = new Date()) {
  if (task?.version !== 1 || task.source !== "offline-local" || task.adminAuthorized !== false || task.productionAuthorized !== false || task.state !== "pending") fail("invalid_offline_task");
  const packageHash = validateBinding(task.binding);
  validateRuntime(task.targetRuntime);
  if (task.packageHash !== packageHash || !HASH.test(task.nonce ?? "") || !/^[a-f0-9]{32}$/.test(task.id ?? "") || !ID.test(task.assignedVerifier ?? "")) fail("invalid_task_binding");
  const created = Date.parse(task.createdAt), expires = Date.parse(task.expiresAt);
  if (!Number.isFinite(created) || !Number.isFinite(expires) || expires <= created || expires - created > 3600000 || now.getTime() < created || now.getTime() >= expires) fail("task_expired_or_invalid_deadline");
  if (observation?.taskId !== task.id || observation.nonce !== task.nonce) fail("challenge_mismatch");
  if (observation.packageHash !== packageHash || !exact(observation.binding, task.binding)) fail("package_binding_mismatch");
  if (observation.verifierId !== task.assignedVerifier) fail("verifier_identity_mismatch");
  if (!exact(observation.targetRuntime, task.targetRuntime)) fail("target_runtime_mismatch");

  const blockers = ["trusted_executor_channel_missing"];
  const structural = observation.structural?.complete === true ? "passed" : "unproven";
  const command = observation.process;
  const processOK = command?.exitCode === 0 && command.timedOut === false && command.truncated === false && command.spawnError === false;
  const decoderOK = structural === "passed" && processOK && observation.decoder?.sessionMatched === true && observation.decoder?.allPages === true && observation.decoder?.turns === task.binding.expectedTurns;
  const events = observation.events;
  const expected = ["marker-user", "completed-assistant", "followup-user", "completed-assistant"];
  const sequenceOK = Array.isArray(events) && events.length === 4 && events.every((event, index) => event.kind === expected[index] && event.nonce === task.nonce && event.sessionMatched === true && (index % 2 === 0 || event.completed === true));
  const newTurnOK = decoderOK && sequenceOK && observation.transcriptGrew === true;
  if (structural !== "passed") blockers.push("structural_observation_missing");
  if (!processOK) blockers.push("complete_process_observation_missing");
  if (!decoderOK) blockers.push("full_native_turn_observation_missing");
  if (!sequenceOK) blockers.push("marker_or_followup_observation_missing");
  if (observation.transcriptGrew !== true) blockers.push("transcript_growth_missing");
  return {
    version: 1, source: "offline-local", taskId: task.id, packageHash,
    observedAt: now.toISOString(), taskState: "unproven", trust: "unproven",
    structuralObservation: structural, nativeDecoderObservation: decoderOK ? "passed" : "unproven",
    newTurnObservation: newTurnOK ? "passed" : "unproven",
    productionAuthorized: false, blockers,
  };
}

async function boundedJSON(path) {
  const handle = await open(path, "r");
  try {
    const info = await handle.stat();
    if (!info.isFile() || info.size > CAP) fail("input_limit_exceeded");
    const bytes = Buffer.alloc(CAP + 1);
    const result = await handle.read(bytes, 0, bytes.length, 0);
    if (result.bytesRead > CAP) fail("input_limit_exceeded");
    return JSON.parse(bytes.subarray(0, result.bytesRead).toString("utf8"));
  } finally { await handle.close(); }
}

export async function main(argv) {
  const [mode, ...args] = argv;
  const options = {};
  for (let i = 0; i < args.length; i += 2) {
    if (!["--input", "--task", "--observation", "--out"].includes(args[i]) || !args[i + 1] || options[args[i]]) fail("invalid_arguments");
    options[args[i]] = args[i + 1];
  }
  if (!options["--out"]) fail("missing_output");
  let result;
  if (mode === "task" && options["--input"]) result = createTask(await boundedJSON(options["--input"]));
  else if (mode === "report" && options["--task"] && options["--observation"]) {
    const task = await boundedJSON(options["--task"]);
    result = validateReport(task, await boundedJSON(options["--observation"]));
    // Exclusive, per-task consume marker prevents offline result replay. This is
    // local bookkeeping, not an authenticated verifier receipt.
    const ledger = await open(`${resolve(options["--task"])}.consumed`, "wx", 0o600);
    try {
      // The durable ledger embeds the full sanitized report BEFORE output. A failed
      // output leaves a recoverable report, and retry never emits a second report.
      await ledger.writeFile(JSON.stringify({ taskId: task.id, packageHash: task.packageHash, report: result }));
      await ledger.sync();
    } finally { await ledger.close(); }
  } else fail("invalid_arguments");
  await writeFile(options["--out"], JSON.stringify(result, null, 2) + "\n", { flag: "wx", mode: 0o600 });
  console.log(mode === "task" ? "offline-task-pending" : "offline-report-unproven");
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  main(process.argv.slice(2)).catch((error) => {
    // Never echo input, file paths, arbitrary parser messages or environment secrets.
    const code = /^[a-z_]+$/.test(error.message ?? "") ? error.message : "offline_contract_error";
    console.error(code); process.exitCode = 1;
  });
}
