import assert from "node:assert/strict";
import test from "node:test";
import { candidateTitle } from "./candidateTitle.ts";

test("a serialized request payload shows its request text", () => {
  assert.equal(
    candidateTitle(
      '{"request":"这篇论文用了什么方法","correction":""}',
      "native",
    ),
    "这篇论文用了什么方法",
  );
});

test("a prompt field is used when request is absent", () => {
  assert.equal(
    candidateTitle('{"prompt":"  Reply with exactly: OK  "}', "native"),
    "Reply with exactly: OK",
  );
});

test("plain titles pass through untouched", () => {
  assert.equal(
    candidateTitle("下载 AI 工具安装脚本", "native"),
    "下载 AI 工具安装脚本",
  );
});

test("unusable JSON keeps the original title", () => {
  const raw = '{"correction":"x","request":{"nested":true}}';
  assert.equal(candidateTitle(raw, "native"), raw);
  assert.equal(candidateTitle("{not json", "native"), "{not json");
  assert.equal(candidateTitle("[1,2]", "native"), "[1,2]");
});

test("empty titles fall back to the native key", () => {
  assert.equal(candidateTitle("", "codex:session"), "codex:session");
  assert.equal(candidateTitle("   ", "codex:session"), "codex:session");
});

test("an overlong request field is not promoted", () => {
  const raw = JSON.stringify({ request: "x".repeat(201) });
  assert.equal(candidateTitle(raw, "native"), raw);
});
