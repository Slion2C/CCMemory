import assert from "node:assert/strict";
import { test } from "node:test";
import type { StructuredMeta } from "./api.ts";
import {
  aggregateTurns,
  findToolCall,
  indexToolCall,
  mergePairedToolResult,
} from "./conversationModel.ts";

test("merges a tool result into its call by callId fields", () => {
  const call = {
    text: "npm install",
    meta: {
      kind: "tool_call",
      callId: "call-1",
      toolName: "exec",
      summary: "npm install",
      files: [{ path: "package.json", additions: 2 }],
    } satisfies StructuredMeta,
  };
  const result = {
    text: "installed",
    meta: {
      kind: "tool_result",
      callId: "call-1",
      isError: true,
      bodyOmitted: true,
      files: [{ path: "ignored.json", deletions: 9 }],
    } satisfies StructuredMeta,
  };
  const paired = mergePairedToolResult(call, result);
  assert.equal(paired.text, "npm install\ninstalled");
  assert.equal(paired.isError, true);
  assert.equal(paired.bodyOmitted, true);
  // The call owns the card metadata and its files win over the result's files.
  assert.equal(paired.meta.kind, "tool_call");
  assert.equal(paired.meta.toolName, "exec");
  assert.equal(paired.meta.summary, "npm install");
  assert.deepEqual(paired.meta.files, [{ path: "package.json", additions: 2 }]);
});

test("result files fill a call that had no diff preview", () => {
  const paired = mergePairedToolResult(
    { text: "", meta: { kind: "tool_call", callId: "c" } },
    {
      text: "done",
      meta: {
        kind: "tool_result",
        callId: "c",
        files: [{ path: "a.ts", additions: 1 }],
      },
    },
  );
  assert.equal(paired.text, "done");
  assert.deepEqual(paired.meta.files, [{ path: "a.ts", additions: 1 }]);
  // Flags stay false when neither side set them.
  assert.equal(paired.isError, false);
  assert.equal(paired.bodyOmitted, false);
});

test("call index pairs only callIds that were rendered", () => {
  const index = new Map<string, number>();
  indexToolCall(index, "a", 3);
  indexToolCall(index, undefined, 4);
  assert.equal(index.size, 1);
  assert.equal(findToolCall(index, { kind: "tool_result", callId: "a" }), 3);
  assert.equal(
    findToolCall(index, { kind: "tool_result", callId: "missing" }),
    undefined,
  );
  assert.equal(findToolCall(index, { kind: "tool_result" }), undefined);
});

test("aggregateTurns starts user turns, appends agent items and keeps notices", () => {
  const items = [
    { kind: "text", role: "user", text: "问题" },
    { kind: "text", role: "agent", text: "回答一" },
    { kind: "tools", calls: ["t1"] },
    { kind: "text", role: "agent", text: "回答二" },
    { kind: "notice", text: "系统提示" },
    { kind: "text", role: "user", text: "追问" },
    { kind: "card", meta: {} },
  ] as const;
  const turns = aggregateTurns(items, (item) =>
    item.kind === "notice"
      ? { kind: "notice", text: item.text }
      : item.kind === "text" && item.role === "user"
        ? { kind: "user" }
        : { kind: "agent" },
  );
  assert.deepEqual(
    turns.map((turn) => (turn.kind === "notice" ? "notice" : turn.role)),
    ["user", "agent", "notice", "user", "agent"],
  );
  const agent = turns[1];
  assert.equal(agent.kind, "turn");
  if (agent.kind === "turn") {
    assert.deepEqual(agent.items, [
      { kind: "text", role: "agent", text: "回答一" },
      { kind: "tools", calls: ["t1"] },
      { kind: "text", role: "agent", text: "回答二" },
    ]);
  }
  // A notice resets the agent run: the card opens a fresh agent turn.
  const last = turns.at(-1);
  assert.equal(last?.kind, "turn");
  if (last?.kind === "turn") assert.equal(last.items.length, 1);
});

test("aggregateTurns handles empty input and an agent-only start", () => {
  assert.deepEqual(aggregateTurns([], () => ({ kind: "agent" })), []);
  const turns = aggregateTurns([{ role: "assistant", text: "hi" }], () => ({
    kind: "agent",
  }));
  assert.equal(turns.length, 1);
  assert.equal(turns[0].kind, "turn");
  if (turns[0].kind === "turn") assert.equal(turns[0].role, "agent");
});
