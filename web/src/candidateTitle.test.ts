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

test("a JSON title truncated mid-object still shows the request text", () => {
  const raw =
    '{"request":"这篇论文用了什么方法","correction":"","harnessBrief":"Use a model-driven Agent loop. Int…';
  assert.equal(candidateTitle(raw, "native"), "这篇论文用了什么方法");
});

test("escaped request values are decoded once", () => {
  const raw =
    '{"request":"第一行\\n第二行 \\"引用\\" \\u4e2d文","correction":"","harnessBrief":"…';
  assert.equal(candidateTitle(raw, "native"), '第一行 第二行 "引用" 中文');
});

test("a truncated request value keeps its visible prefix", () => {
  assert.equal(
    candidateTitle('{"request":"这是一个很长的问…', "native"),
    "这是一个很长的问",
  );
});

test("nested objects never donate their own request field", () => {
  const raw = '{"correction":{"request":"nested-value"},"harnessBrief":"…';
  assert.equal(candidateTitle(raw, "native"), raw);
});

test("a truncated prompt field is used when request is absent", () => {
  assert.equal(
    candidateTitle('{"prompt":"Reply with exactly: OK","note":"…', "native"),
    "Reply with exactly: OK",
  );
});
