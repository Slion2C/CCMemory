import { test, expect, type Page } from "@playwright/test";
import { buildServerBinary, createWorkspace, startServer, stopServer, removeWorkspace, type Workspace, type ServerHandle } from "./helpers";

// The 对话 tab opens on the newest projection window, pages older history
// explicitly, and keeps its incremental cursor at the tail. Loading history must
// never be a precondition for receiving a new reply.
let workspace: Workspace;
let server: ServerHandle;

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("conversation-latest-");
  server = await startServer({ workspace });
});
test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

type Msg = { role: string; text: string; timestamp?: string };

function record(seq: number, text: string, role = "assistant") {
  // Long enough that the tail window overflows the scroll area, which is what
  // makes "reading older messages" meaningful for the scroll assertions.
  const padding = " 这是用于填满滚动区域的长消息内容。".repeat(40);
  return {
    seq,
    kind: "projection",
    projection: { recordId: `r${seq}`, messages: [{ role, text: text + padding, timestamp: `2026-11-10T08:0${seq}:00Z` } as Msg] },
  };
}

async function mount(page: Page) {
  const state = {
    conversation: [] as { before: number; limit: number }[],
    live: [] as number[],
    released: false,
    earlierLoaded: false,
  };
  await page.route("**/api/**", async (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    let body: unknown = {};
    if (path === "/api/auth/status") {
      body = { mode: "hub", authenticated: true, admin: true, allowedRepos: ["*"] };
    } else if (path === "/api/hub/sessions") {
      body = [{
        id: "latest", title: "长会话最新消息", agent: "codex", repoKey: "local:latest", copies: [],
        state: {
          lineageId: "latest", currentRun: "run",
          runs: { run: { id: "run", state: "running", runtime: { deviceId: "device", runtimeId: "rt", generation: 1 }, copyId: "copy" } },
          checkpoints: {}, historyHead: { recordCount: 0, historyOffset: 0, chainHash: "" },
        },
      }];
    } else if (path === "/api/hub/devices") {
      body = { devices: [{ id: "device", name: "测试 Runner", online: true }] };
    } else if (path === "/api/hub/candidates") {
      body = { candidates: [] };
    } else if (path.endsWith("/conversation")) {
      const before = Number(url.searchParams.get("before") ?? "0");
      const limit = Number(url.searchParams.get("limit") ?? "128");
      state.conversation.push({ before, limit });
      if (before === 0) {
        // A long session: the newest window is the tail, older history exists.
        body = {
          kind: "projection", authority: "history-only",
          items: [record(6, "第六个旧消息"), record(7, "第七个旧消息"), record(8, "最新消息：第八条")],
          oldestSeq: 6, newestSeq: 8, hasEarlier: true,
        };
      } else {
        state.earlierLoaded = true;
        body = {
          kind: "projection", authority: "history-only",
          items: [record(4, "第四条更早消息"), record(5, "第五条更早消息")],
          oldestSeq: 4, newestSeq: 5, hasEarlier: false,
        };
      }
    } else if (path.endsWith("/live/projection")) {
      const after = Number(url.searchParams.get("after") ?? "0");
      state.live.push(after);
      // Nothing new until released; then one pushed reply for the open cursor.
      body = state.released && after >= 8
        ? { kind: "projection", authority: "history-only", items: [record(9, "新回复：无需加载更多也能看到")], next: 9, hasMore: false }
        : { kind: "projection", authority: "history-only", items: [], next: after, hasMore: false };
    }
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  });
  await page.goto(server.url);
  await page.getByRole("button", { name: /长会话最新消息/ }).click();
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(page.getByTestId("hub-chat-view")).toBeVisible();
  return state;
}

test("打开对话即显示最新消息，历史仍在上一页", async ({ page }) => {
  const state = await mount(page);
  const bubbles = page.getByTestId("hub-chat-message");
  await expect(bubbles).toHaveCount(3);
  await expect(bubbles.last()).toContainText("最新消息：第八条");
  await expect(page.getByTestId("hub-chat-earlier")).toBeVisible();
  // The first read is the tail window, not the oldest page.
  expect(state.conversation[0]).toMatchObject({ before: 0 });
  await expect(page.getByTestId("hub-chat-sync")).toContainText("已追到最新");
});

test("加载更早消息不会阻塞实时游标", async ({ page }) => {
  const state = await mount(page);
  await page.getByTestId("hub-chat-earlier").click();
  await expect(page.getByTestId("hub-chat-earlier")).toHaveCount(0);
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(5);
  await expect(page.getByTestId("hub-chat-message").first()).toContainText("第四条更早消息");
  expect(state.earlierLoaded).toBe(true);
  // Older history used a `before` cursor and did not disturb the tail reads.
  expect(state.conversation[1]).toMatchObject({ before: 6 });
});

test("不点任何按钮也能收到新回复", async ({ page }) => {
  const state = await mount(page);
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(3);
  state.released = true;
  // A Hub live notification must trigger an immediate catch-up; the 2s fallback
  // poll alone would also do it, so assert on the notification path.
  await page.evaluate(() => {
    window.dispatchEvent(new CustomEvent("agentrepo-change", { detail: "live" }));
  });
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(4, { timeout: 3000 });
  await expect(page.getByTestId("hub-chat-message").last()).toContainText("新回复：无需加载更多也能看到");
  // Tail reads continue at the newest cursor instead of restarting from zero.
  expect(state.live.every((after) => after >= 8)).toBe(true);
});

test("阅读旧消息时新回复不抢滚动位置，回到最新立即追赶", async ({ page }) => {
  const state = await mount(page);
  const scroll = page.getByTestId("hub-chat-scroll");
  await scroll.evaluate((element) => { element.scrollTop = 0; });
  await expect(page.getByTestId("hub-chat-jump")).toBeVisible();
  state.released = true;
  await page.evaluate(() => {
    window.dispatchEvent(new CustomEvent("agentrepo-change", { detail: "live" }));
  });
  await expect(page.getByTestId("hub-chat-jump")).toContainText("有新消息", { timeout: 3000 });
  expect(await scroll.evaluate((element) => element.scrollTop)).toBeLessThan(60);
  await page.getByTestId("hub-chat-jump").click();
  await expect(page.getByTestId("hub-chat-jump")).toHaveCount(0);
  await expect(page.getByTestId("hub-chat-message").last()).toContainText("新回复：无需加载更多也能看到");
});
