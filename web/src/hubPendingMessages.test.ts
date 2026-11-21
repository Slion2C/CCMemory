import assert from "node:assert/strict";
import { test } from "node:test";
import type { Message } from "./api.ts";
import {
  countCanonicalUserMessages,
  normalizeMessageText,
  pruneExpiredPendingMessages,
  reconcilePendingMessages,
  type PendingHubMessage,
} from "./hubPendingMessages.ts";

const message = (
  role: Message["role"],
  text: string,
  time?: string,
  meta?: Message["meta"],
): Message => ({ role, text, time, meta });

const pending = (
  id: string,
  text: string,
  baselineUserCount: number,
  anchor?: { text: string; time?: string },
  sentAt = new Date(0).toISOString(),
  status: PendingHubMessage["status"] = "sent",
): PendingHubMessage => ({
  id,
  text,
  baselineUserCount,
  anchorText: anchor?.text,
  anchorTime: anchor?.time,
  sentAt,
  status,
});

const now = Date.parse("2026-11-20T12:00:00Z");
const recent = new Date(now - 5_000).toISOString();

test("counts user text records only", () => {
  assert.equal(
    countCanonicalUserMessages([
      message("user", "第一问"),
      message("assistant", "回答"),
      message("user", "", undefined, { kind: "text" }),
      message("user", "工具说明", undefined, { kind: "tool_result" }),
      message("user", "第二问"),
    ]),
    2,
  );
});

test("normalizes CRLF and edge whitespace for matching", () => {
  assert.equal(normalizeMessageText("a\r\nb\r\n"), "a\nb");
  assert.equal(normalizeMessageText("  测试 \n"), "测试");
});

test("keeps a repeated old text from clearing the new bubble", () => {
  // History already contains 测试; the new bubble is anchored after it.
  const canonical = [message("user", "测试", "2026-11-20T11:00:00Z")];
  const entry = pending("a", "测试", 1, { text: "测试", time: "2026-11-20T11:00:00Z" }, recent);
  assert.equal(
    reconcilePendingMessages([entry], canonical, now).length,
    1,
  );
  // Once the new record arrives, the anchor still points at the old record.
  const synced = [
    ...canonical,
    message("user", "测试", "2026-11-20T11:59:00Z"),
  ];
  assert.deepEqual(reconcilePendingMessages([entry], synced, now), []);
});

test("reconciles sequential sends in FIFO order", () => {
  const base = message("user", "请开始", "2026-11-20T11:00:00Z");
  const synced = [
    base,
    message("user", "A", "2026-11-20T11:58:00Z"),
    message("user", "B", "2026-11-20T11:59:00Z"),
  ];
  const entries = [
    pending("a", "A", 1, { text: "请开始", time: "2026-11-20T11:00:00Z" }, recent),
    pending("b", "B", 1, { text: "请开始", time: "2026-11-20T11:00:00Z" }, recent),
  ];
  assert.equal(reconcilePendingMessages(entries, synced, now).length, 0);
});

test("matches CRLF payloads against canonical newline text", () => {
  const entry = pending("a", "测试\r\n后面", 0, undefined, recent);
  assert.equal(
    reconcilePendingMessages([entry], [message("user", "测试\n后面\n")], now)
      .length,
    0,
  );
});

test("sending entries are not cleared early", () => {
  const entry = pending("a", "hello", 0, undefined, recent, "sending");
  assert.equal(
    reconcilePendingMessages([entry], [message("user", "hello")], now).length,
    1,
  );
});

test("expires stale echoes without touching fresh ones", () => {
  const stale = new Date(now - 300_000).toISOString();
  const result = reconcilePendingMessages(
    [
      pending("old", "/clear", 0, undefined, stale),
      pending("new", "hello", 0, undefined, recent),
    ],
    [],
    now,
  );
  assert.deepEqual(
    result.map((item) => item.id),
    ["new"],
  );
});

test("pruneExpiredPendingMessages keeps entries inside the age window", () => {
  const stale = new Date(now - 200_000).toISOString();
  const result = pruneExpiredPendingMessages(
    [
      pending("old", "/clear", 0, undefined, stale),
      pending("new", "hello", 0, undefined, recent),
    ],
    now,
  );
  assert.deepEqual(
    result.map((item) => item.id),
    ["new"],
  );
});

test("an unmatched later message does not consume an earlier match twice", () => {
  const result = reconcilePendingMessages(
    [
      pending("a", "same", 0, undefined, recent),
      pending("b", "same", 0, undefined, recent),
    ],
    [message("user", "same")],
    now,
  );
  assert.deepEqual(
    result.map((item) => item.id),
    ["b"],
  );
});

test("a slid history window does not stop the new record from matching", () => {
  // At send time the window held the anchor at index 0. Later the window slid far
  // forward, so the anchor is gone and old indices no longer describe the window.
  const entry = pending("a", "hello", 1, { text: "旧锚点" }, recent);
  const window = [
    message("user", "窗口首条"),
    message("assistant", "回答"),
    message("user", "hello"),
  ];
  assert.deepEqual(reconcilePendingMessages([entry], window, now), []);
});

test("prepending older history keeps the anchor instead of clearing on old text", () => {
  const entry = pending(
    "a",
    "重复文本",
    2,
    {
      text: "重复文本",
      time: "2026-11-20T11:30:00Z",
    },
    recent,
  );
  // Loading an earlier page prepended another 重复文本 before the anchor; it must
  // not be consumed as the newly sent record.
  const prepended = [
    message("user", "更早的问题"),
    message("user", "重复文本", "2026-11-20T11:00:00Z"),
    message("user", "另一问", "2026-11-20T11:20:00Z"),
    message("user", "重复文本", "2026-11-20T11:30:00Z"),
  ];
  assert.equal(reconcilePendingMessages([entry], prepended, now).length, 1);
  const synced = [
    ...prepended,
    message("user", "重复文本", "2026-11-20T11:59:00Z"),
  ];
  assert.deepEqual(reconcilePendingMessages([entry], synced, now), []);
});

