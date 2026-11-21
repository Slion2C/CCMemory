import assert from "node:assert/strict";
import test from "node:test";

import {
  addHubDrafts,
  clearHubDraftAttachments,
  getHubDraftState,
  patchHubDraftAttachment,
  removeHubDraftAttachment,
  setHubDraftError,
  setHubDraftText,
  subscribeHubDrafts,
  type HubDraftAttachment,
} from "./hubDrafts.ts";

function draft(id: string): HubDraftAttachment {
  return {
    id,
    file: { name: `${id}.png`, size: 64, type: "image/png" } as unknown as File,
    preview: `blob:${id}`,
    status: "uploading",
  };
}

test("会话草稿按 sessionId 隔离并能在重挂载后读回", () => {
  setHubDraftText("session-a", "没有发送的文字");
  addHubDrafts("session-a", [draft("a1")]);
  setHubDraftError("session-a", "上一次失败");

  // A remount only re-subscribes; the module-level store keeps the draft.
  const unsubscribe = subscribeHubDrafts("session-a", () => {});
  unsubscribe();
  const restored = getHubDraftState("session-a");
  assert.equal(restored.text, "没有发送的文字");
  assert.equal(restored.drafts.length, 1);
  assert.equal(restored.drafts[0].id, "a1");
  assert.equal(restored.error, "上一次失败");

  // Another session must start empty and never see the first one's draft.
  assert.deepEqual(getHubDraftState("session-b"), {
    text: "",
    drafts: [],
    error: "",
  });
});

test("上传状态按草稿 id 精确更新，删除与清空返回被移除的草稿", () => {
  addHubDrafts("session-c", [draft("c1"), draft("c2")]);
  patchHubDraftAttachment("session-c", "c1", {
    status: "ready",
    uploaded: { sha256: "a".repeat(64), name: "c1.png", size: 64, mime: "image/png" },
    error: "",
  });
  const ready = getHubDraftState("session-c").drafts.find(
    (item) => item.id === "c1",
  );
  assert.equal(ready?.status, "ready");
  assert.equal(ready?.uploaded?.sha256, "a".repeat(64));

  const removed = removeHubDraftAttachment("session-c", "c2");
  assert.equal(removed?.id, "c2");
  assert.deepEqual(
    getHubDraftState("session-c").drafts.map((item) => item.id),
    ["c1"],
  );
  assert.equal(removeHubDraftAttachment("session-c", "missing"), undefined);

  const cleared = clearHubDraftAttachments("session-c");
  assert.deepEqual(
    cleared.map((item) => item.id),
    ["c1"],
  );
  assert.equal(getHubDraftState("session-c").drafts.length, 0);
  // Clearing attachments keeps the unsent text.
  setHubDraftText("session-c", "保留文本");
  assert.equal(getHubDraftState("session-c").text, "保留文本");
});

test("订阅者在草稿变化时收到通知，退订后不再收到", () => {
  let calls = 0;
  const unsubscribe = subscribeHubDrafts("session-d", () => {
    calls += 1;
  });
  setHubDraftText("session-d", "x");
  assert.equal(calls, 1);
  setHubDraftText("session-d", "x");
  assert.equal(calls, 1, "unchanged text must not notify");
  unsubscribe();
  setHubDraftText("session-d", "y");
  assert.equal(calls, 1);
});
