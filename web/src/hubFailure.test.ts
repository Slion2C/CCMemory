import assert from "node:assert/strict";
import test from "node:test";

import {
  failure,
  requiresRecoveryConfirmation,
  requiresRuntimeReplacement,
} from "./hubFailure.ts";

test("fenced errors point at the pending runtime replacement", () => {
  const text = failure(new Error("fenced"));
  assert.match(text, /设备/);
  assert.match(text, /运行实例/);
  assert.doesNotMatch(text, /重新选择 Runner/);
});

test("known Hub codes keep their operator-facing copy", () => {
  assert.match(failure(new Error("protocol_conflict")), /刷新/);
  assert.match(
    failure(new Error("recovery_confirmation_required")),
    /异常恢复/,
  );
});

test("恢复确认判断读取原始服务端错误码", () => {
  const error = new Error("recovery_confirmation_required");
  assert.equal(requiresRecoveryConfirmation(error), true);
  assert.equal(failure(error), "旧运行尚无停止证明，需要显式确认异常恢复。");
});

test("翻译后的恢复提示不会再次被当作用户可见错误码", () => {
  assert.equal(
    requiresRecoveryConfirmation(
      new Error("旧运行尚无停止证明，需要显式确认异常恢复。"),
    ),
    false,
  );
  assert.equal(requiresRecoveryConfirmation(new Error("fenced")), false);
});

test("fenced 启动错误触发运行实例替换弹窗", () => {
  assert.equal(requiresRuntimeReplacement(new Error("fenced")), true);
  assert.equal(
    requiresRuntimeReplacement(new Error("protocol_conflict")),
    false,
  );
});

test("占用类失败在缺少服务端消息时也有可读文案", () => {
  // Older Hub rows recorded the reason without a message; the UI must still
  // tell the operator which terminal to close.
  assert.match(failure(new Error("native_busy")), /另一个 AgentRepo 实例/);
  assert.match(
    failure(new Error("native_probe_unknown")),
    /无法确认会话是否已被占用/,
  );
});
