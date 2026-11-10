import { test, expect } from "@playwright/test";
import { groupMessages, isPlatformEnvelope } from "../src/chatItems";
import type { Message } from "../src/api";

test("只有完整平台封装折叠为系统信息，普通引用保持用户身份", () => {
  expect(isPlatformEnvelope("<environment_context>cwd: /app</environment_context>")).toBe(true);
  for (const value of ["请解释 <environment_context> 的作用", "```xml\n<environment_context>x</environment_context>\n```", "<environment_context>未闭合", "<environment_context>x</environment_context> 后面是我的问题"]) {
    expect(isPlatformEnvelope(value)).toBe(false);
  }
  const items = groupMessages([
    { role: "user", text: "<environment_context>cwd: /app</environment_context>" },
    { role: "user", text: "这是我对 <environment_context> 的问题" },
    { role: "assistant", text: "这是解释。" },
  ]);
  expect(items.map((item) => item.kind)).toEqual(["notice", "text", "text"]);
});

test("无正文结构化工具按 callId 配对且不跨发言移动结果", () => {
  const call: Message = { role: "tool", text: "", meta: { kind: "tool_call", callId: "a", toolName: "shell", summary: "运行测试" } };
  const result: Message = { role: "tool", text: "", meta: { kind: "tool_result", callId: "a", isError: false, bodyOmitted: true } };
  const paired = groupMessages([call, result]);
  expect(paired).toHaveLength(1);
  expect(paired[0].kind).toBe("execution_group");
  if (paired[0].kind !== "execution_group") throw new Error("missing group");
  expect(paired[0].tools).toHaveLength(1);
  expect(paired[0].tools[0].pending).toBe(false);
  expect(paired[0].tools[0].resultKnown).toBe(true);
  expect(paired[0].tools[0].meta.bodyOmitted).toBe(true);
  const separated = groupMessages([call, { role: "assistant", text: "中间说明" }, result], true);
  expect(separated.map((item) => item.kind)).toEqual(["execution_group", "text", "execution_group"]);
  if (separated[0].kind !== "execution_group") throw new Error("missing old group");
  expect(separated[0].tools[0].pending).toBe(false);
});

test("计划、审批、提问单独保留，未知消息不会冒充 assistant", () => {
  const items = groupMessages([
    { role: "tool", text: "", meta: { kind: "plan", plan: [{ step: "检查", status: "completed" }] } },
    { role: "tool", text: "", meta: { kind: "approval_request", summary: "需要确认命令" } },
    { role: "tool", text: "", meta: { kind: "question", questions: [{ prompt: "请选择" }] } },
    { role: "observer" as Message["role"], text: "未知来源原文" },
  ]);
  expect(items.map((item) => item.kind)).toEqual(["tool", "tool", "tool", "text"]);
  expect(items[3]).toMatchObject({ kind: "text", role: "observer", text: "未知来源原文" });
});
