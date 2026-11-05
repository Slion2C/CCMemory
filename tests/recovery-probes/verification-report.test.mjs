import test from "node:test";
import assert from "node:assert/strict";
import { mkdtemp, readFile, writeFile, rm } from "node:fs/promises";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { createTask, validateReport, main } from "../../scripts/recovery-probes/verification-report.mjs";

const hash = "a".repeat(64);
const input = () => ({
  assignedVerifier: "offline-diagnostic", targetRuntime: { deviceId: "fixture", runtimeId: "runtime", machineId: "machine", generation: 1 },
  binding: { agent: "codex", agentVersion: "0.164.0", agentBinarySHA256: hash, manifestSHA256: hash, nativeCutSHA256: hash, nativeCutOffset: 100,
    covers: { hash, offset: 100, records: 2 }, codeManifestSHA256: hash, codeBundleSHA256: hash, codeTreeOID: "b".repeat(40), codeObjectFormat: "sha1", nativeSessionID: "fixture-session", rulesVersion: "rules-v1", expectedTurns: 2 },
});
const now = new Date("2026-11-04T00:00:00Z");
function observation(task) {
  return { taskId: task.id, nonce: task.nonce, packageHash: task.packageHash, binding: structuredClone(task.binding), verifierId: task.assignedVerifier,
    targetRuntime: structuredClone(task.targetRuntime), structural: { complete: true }, process: { exitCode: 0, timedOut: false, truncated: false, spawnError: false },
    decoder: { sessionMatched: true, allPages: true, turns: 2 }, transcriptGrew: true,
    events: ["marker-user", "completed-assistant", "followup-user", "completed-assistant"].map((kind) => ({ kind, nonce: task.nonce, sessionMatched: true, completed: true })) };
}

test("Git tree OIDs bind actual object formats and session identity is required", () => {
  assert.doesNotThrow(() => createTask(input(), now));
  const sha256 = input(); sha256.binding.codeTreeOID = hash; sha256.binding.codeObjectFormat = "sha256";
  assert.doesNotThrow(() => createTask(sha256, now));
  const wrong = input(); wrong.binding.codeTreeOID = hash;
  assert.throws(() => createTask(wrong, now), /code_tree_oid/);
  const missing = input(); delete missing.binding.nativeSessionID;
  assert.throws(() => createTask(missing, now), /native_session/);
});

test("complete synthetic new turns remain unproven and never authorize production", () => {
  const task = createTask(input(), now);
  const report = validateReport(task, observation(task), now);
  assert.equal(report.newTurnObservation, "passed");
  assert.equal(report.taskState, "unproven");
  assert.equal(report.productionAuthorized, false);
  assert.deepEqual(report.blockers, ["trusted_executor_channel_missing"]);
  assert.equal(JSON.stringify(report).includes(task.nonce), false);
});

test("exact tuple, challenge, identity and deadline mismatches fail closed", () => {
  for (const change of [
    (o) => { o.binding.manifestSHA256 = "b".repeat(64); },
    (o) => { o.binding.agentVersion = "different"; },
    (o) => { o.binding.nativeSessionID = "other-session"; },
    (o) => { o.nonce = "b".repeat(64); },
    (o) => { o.taskId = "wrong"; },
    (o) => { o.verifierId = "other"; },
    (o) => { o.targetRuntime.generation++; },
  ]) {
    const task = createTask(input(), now), o = observation(task); change(o);
    assert.throws(() => validateReport(task, o, now));
  }
  const task = createTask(input(), now);
  assert.throws(() => validateReport(task, observation(task), new Date(now.getTime() + 600000)), /expired/);
  assert.throws(() => createTask({ ...input(), ttlSeconds: 3601 }, now), /deadline/);
});

test("structural decode is distinct from complete native turns and followup", () => {
  for (const change of [
    (o) => { delete o.process; },
    (o) => { o.process.timedOut = true; },
    (o) => { o.process.truncated = true; },
    (o) => { o.decoder.turns = 1; },
    (o) => { o.decoder.allPages = false; },
    (o) => { o.events.shift(); },
    (o) => { o.events.splice(2, 2); },
    (o) => { o.events[3].completed = false; },
    (o) => { o.events[2].nonce = "old"; },
    (o) => { o.transcriptGrew = false; },
  ]) {
    const task = createTask(input(), now), o = observation(task); change(o);
    const report = validateReport(task, o, now);
    assert.equal(report.structuralObservation, "passed");
    assert.equal(report.newTurnObservation, "unproven");
    assert.equal(report.productionAuthorized, false);
  }
});

test("offline CLI exclusive consume prevents duplicate reports and preserves failed-output report", async () => {
  const dir = await mkdtemp(join(tmpdir(), "ccmemory-offline-report-"));
  try {
    const task = createTask(input()), o = observation(task);
    const taskPath = join(dir, "task.json"), obsPath = join(dir, "observation.json"), output = join(dir, "report.json");
    await writeFile(taskPath, JSON.stringify(task)); await writeFile(obsPath, JSON.stringify(o));
    const args = ["report", "--task", taskPath, "--observation", obsPath, "--out", output];
    const results = await Promise.allSettled([main(args), main(args)]);
    assert.equal(results.filter((r) => r.status === "fulfilled").length, 1);
    assert.equal(JSON.parse(await readFile(output)).productionAuthorized, false);
    const task2 = createTask(input()), task2Path = join(dir, "task2.json");
    await writeFile(task2Path, JSON.stringify(task2)); await writeFile(obsPath, JSON.stringify(observation(task2)));
    await assert.rejects(main(["report", "--task", task2Path, "--observation", obsPath, "--out", output]));
    const ledger = JSON.parse(await readFile(`${task2Path}.consumed`));
    assert.equal(ledger.report.productionAuthorized, false);
    assert.equal(ledger.report.taskId, task2.id);
  } finally { await rm(dir, { recursive: true, force: true }); }
});
