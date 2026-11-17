import assert from "node:assert/strict";
import { test } from "node:test";
import type { Message } from "./api.ts";
import {
  buildConversationItems,
  summarizeToolCalls,
} from "./hubConversationModel.ts";

const message = (
  role: Message["role"],
  text: string,
  meta?: Message["meta"],
): Message => ({ role, text, meta });

test("pairs a tool call and its result by callId", () => {
  const items = buildConversationItems([
    message("tool", "", {
      kind: "tool_call",
      callId: "call-1",
      toolName: "exec",
      summary: "npm install",
    }),
    message("tool", "installed", {
      kind: "tool_result",
      callId: "call-1",
      isError: false,
    }),
  ]);
  assert.equal(items.length, 1);
  const group = items[0];
  assert.equal(group.kind, "tools");
  if (group.kind !== "tools") return;
  assert.equal(group.calls.length, 1);
  assert.equal(group.calls[0].name, "exec");
  assert.equal(group.calls[0].text, "installed");
  assert.equal(group.calls[0].pending, false);
});

test("unmatched tool results stay visible as 工具结果", () => {
  const items = buildConversationItems([
    message("tool", "orphan output", {
      kind: "tool_result",
      callId: "missing",
    }),
  ]);
  assert.equal(items.length, 1);
  if (items[0].kind !== "tools") return assert.fail("expected tools");
  assert.equal(items[0].calls[0].name, "工具结果");
});

test("groups consecutive calls and splits them at text", () => {
  const items = buildConversationItems([
    message("tool", "", { kind: "tool_call", callId: "a", toolName: "exec" }),
    message("tool", "ok", { kind: "tool_result", callId: "a" }),
    message("tool", "", { kind: "tool_call", callId: "b", toolName: "sleep" }),
    message("tool", "ok", { kind: "tool_result", callId: "b" }),
    message("assistant", "中间输出"),
    message("tool", "", { kind: "tool_call", callId: "c", toolName: "exec" }),
    message("tool", "ok", { kind: "tool_result", callId: "c" }),
  ]);
  assert.deepEqual(
    items.map((item) => item.kind),
    ["tools", "text", "tools"],
  );
  const first = items[0];
  if (first.kind === "tools") {
    assert.equal(first.calls.length, 2);
    assert.equal(summarizeToolCalls(first.calls).names, "exec ×1 · sleep ×1");
  }
});

test("summary counts duplicate tools and reports failures", () => {
  const items = buildConversationItems([
    message("tool", "", { kind: "tool_call", callId: "a", toolName: "exec" }),
    message("tool", "", { kind: "tool_call", callId: "b", toolName: "exec" }),
    message("tool", "bad", {
      kind: "tool_result",
      callId: "b",
      isError: true,
      bodyOmitted: true,
    }),
  ]);
  if (items[0].kind !== "tools") return assert.fail("expected tools");
  const summary = summarizeToolCalls(items[0].calls);
  assert.equal(summary.count, 2);
  assert.equal(summary.names, "exec ×2");
  assert.equal(summary.errors, 1);
});

test("empty tool rows are skipped and plans stay visible", () => {
  const items = buildConversationItems([
    message("tool", ""),
    message("assistant", "", {
      kind: "plan",
      plan: [{ step: "修复", status: "pending" }],
    }),
  ]);
  assert.equal(items.length, 1);
  assert.equal(items[0].kind, "card");
});

test("running session marks unresolved calls pending", () => {
  const items = buildConversationItems(
    [
      message("tool", "", {
        kind: "tool_call",
        callId: "a",
        toolName: "exec",
      }),
    ],
    true,
  );
  if (items[0].kind !== "tools") return assert.fail("expected tools");
  assert.equal(items[0].calls[0].pending, true);
});
