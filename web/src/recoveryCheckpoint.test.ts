import assert from "node:assert/strict";
import { test } from "node:test";
import {
  checkpointStatus,
  recoverySummary,
  type Checkpoint,
  type HistoryPosition,
  type RecoveryMap,
} from "./recoveryCheckpoint.ts";

const head: HistoryPosition = {
  historyOffset: 800,
  recordCount: 8,
  chainHash: "head-8",
};
const old: HistoryPosition = {
  historyOffset: 500,
  recordCount: 5,
  chainHash: "old-5",
};

function checkpoint(overrides: Partial<Checkpoint> = {}): Checkpoint {
  return {
    coversThrough: head,
    recoverability: "verified",
    captureMode: "live",
    archived: false,
    ...overrides,
  };
}

function proof(evidenceIds: string[] = ["acc-1"]): RecoveryMap[string] {
  return {
    effectiveRecoverability: "verified",
    evidenceIds,
    targets: [
      {
        runtime: { deviceId: "a", runtimeId: "rt-a", generation: 1 },
        copy: {
          copyId: "copy-a",
          deviceId: "a",
          homeId: "home-a",
          fileInstanceId: "file-a",
          nativeKey: "native",
          lineageId: "hub-one",
        },
        evidenceIds,
      },
    ],
  };
}

test("a raw verified label without a derived hint stays partial and not ready", () => {
  const cp = checkpoint();
  const status = checkpointStatus(cp, "cp-head", undefined, head);
  assert.equal(status.key, "partial");
  assert.equal(status.label, "部分证据");
  assert.equal(status.evidenceCount, 0);
  assert.equal(status.targetCount, 0);
});

test("a raw partial claim can display as a known snapshot only with explicit proof and the exact head triple", () => {
  const cp = checkpoint({ recoverability: "partial" });
  const status = checkpointStatus(cp, "cp-head", { "cp-head": proof() }, head);
  assert.equal(status.key, "recoverable");
  assert.equal(status.label, "已验证快照");
  assert.equal(status.evidenceCount, 1);
  assert.equal(status.targetCount, 1);
});

test("explicit proof for an older head displays behind, never recoverable", () => {
  const cp = checkpoint({ coversThrough: old });
  const status = checkpointStatus(cp, "cp-old", { "cp-old": proof() }, head);
  assert.equal(status.key, "behind");
  assert.equal(status.label, "落后历史头");
});

test("verified hint with empty evidence or a revoked partial summary is not ready", () => {
  const empty = checkpointStatus(
    checkpoint(),
    "cp-empty",
    { "cp-empty": proof([]) },
    head,
  );
  assert.equal(empty.key, "partial");
  assert.equal(empty.label, "部分证据");

  const revoked = checkpointStatus(
    checkpoint({ recoverability: "partial" }),
    "cp-revoked",
    {
      "cp-revoked": {
        effectiveRecoverability: "partial",
        evidenceIds: [],
        targets: [],
      },
    },
    head,
  );
  assert.equal(revoked.key, "partial");
  assert.equal(revoked.evidenceCount, 0);
});

test("archived checkpoints stay archived even when explicit proof covers the head", () => {
  const cp = checkpoint({ archived: true });
  const status = checkpointStatus(
    cp,
    "cp-archive",
    { "cp-archive": proof() },
    head,
  );
  assert.equal(status.key, "archived");
  assert.equal(status.label, "已归档");
});

test("a history-only claim stays a history-only snapshot", () => {
  const status = checkpointStatus(
    checkpoint({ recoverability: "history-only" }),
    "cp-history",
    undefined,
    head,
  );
  assert.equal(status.key, "history-only");
  assert.equal(status.label, "仅历史快照");
});

test("the raw label is immutable and never selects a snapshot by itself", () => {
  const cp = checkpoint({ recoverability: "verified" });
  const before = structuredClone(cp);
  const entries = [
    { id: "raw-only", cp, status: checkpointStatus(cp, "raw-only", {}, head) },
    {
      id: "proved",
      cp: checkpoint({ recoverability: "partial" }),
      status: checkpointStatus(
        checkpoint({ recoverability: "partial" }),
        "proved",
        { proved: proof() },
        head,
      ),
    },
  ];
  assert.deepEqual(cp, before);
  assert.equal(cp.recoverability, "verified");
  // Selection defaults filter on the derived status, never on cp.recoverability.
  assert.deepEqual(
    entries
      .filter((entry) => entry.status.key === "recoverable")
      .map((entry) => entry.id),
    ["proved"],
  );
});

test("the evidence summary is compact and omits targets for partial rows", () => {
  const verified = checkpointStatus(
    checkpoint(),
    "cp-head",
    { "cp-head": proof(["acc-1", "acc-2"]) },
    head,
  );
  assert.equal(recoverySummary(verified), "证据 2 条 · 验证目标 1 个");

  const partial = checkpointStatus(
    checkpoint({ recoverability: "partial" }),
    "cp-partial",
    {
      "cp-partial": {
        effectiveRecoverability: "partial",
        evidenceIds: ["acc-2"],
        targets: [
          {
            runtime: { deviceId: "a", runtimeId: "rt-a", generation: 1 },
            copy: { copyId: "copy-a", deviceId: "a" },
            evidenceIds: ["acc-2"],
          },
        ],
      },
    },
    head,
  );
  assert.equal(recoverySummary(partial), "证据 1 条");

  const archived = checkpointStatus(
    checkpoint({ archived: true }),
    "cp-archive",
    { "cp-archive": proof() },
    head,
  );
  assert.equal(recoverySummary(archived), "");
});
