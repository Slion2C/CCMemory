import assert from "node:assert/strict";
import { test } from "node:test";
import { failure } from "./hubFailure.ts";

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
