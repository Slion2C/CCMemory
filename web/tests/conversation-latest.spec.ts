import { test, expect, type Page } from "@playwright/test";
import {
  buildServerBinary,
  createWorkspace,
  startServer,
  stopServer,
  removeWorkspace,
  type Workspace,
  type ServerHandle,
} from "./helpers";
let workspace: Workspace;
let server: ServerHandle;
test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("conversation-scroll-");
  server = await startServer({ workspace });
});
test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

function record(seq: number) {
  return {
    seq,
    kind: "projection",
    projection: {
      recordId: `r${seq}`,
      messages: [
        {
          role: seq % 2 ? "user" : "assistant",
          text: `消息 ${seq}：${"用于验证阅读锚点。".repeat(8)}`,
        },
      ],
    },
  };
}
function deferred() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}
async function hint(page: Page) {
  await page.evaluate(() =>
    window.dispatchEvent(
      new CustomEvent("agentrepo-change", { detail: "live" }),
    ),
  );
}
async function scrollUp(page: Page, top = 0) {
  const scroll = page.getByTestId("hub-chat-scroll");
  await scroll.evaluate((element, top) => {
    element.scrollTop = top;
    element.dispatchEvent(new Event("scroll"));
  }, top);
}

async function mount(
  page: Page,
  options: {
    initialGate?: ReturnType<typeof deferred>;
    historyGate?: ReturnType<typeof deferred>;
    liveGate?: ReturnType<typeof deferred>;
    failInitial?: boolean;
    failHistory?: boolean;
    emptyHistory?: boolean;
  } = {},
) {
  const state = {
    history: [] as number[],
    live: [] as number[],
    initialReads: 0,
    latest: 260,
    olderCalls: 0,
    failInitial: options.failInitial ?? false,
    failHistory: options.failHistory ?? false,
    heldLive: false,
  };
  await page.route("**/api/**", async (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    let body: unknown = {};
    let status = 200;
    if (path === "/api/auth/status")
      body = {
        mode: "hub",
        authenticated: true,
        admin: true,
        allowedRepos: ["*"],
      };
    else if (path === "/api/hub/sessions")
      body = [
        {
          id: "latest",
          title: "长会话最新消息",
          agent: "codex",
          repoKey: "local:latest",
          copies: [],
          state: {
            lineageId: "latest",
            currentRun: "run",
            runs: {
              run: {
                id: "run",
                state: "running",
                runtime: { deviceId: "device", runtimeId: "rt", generation: 1 },
                copyId: "copy",
              },
            },
            checkpoints: {},
            historyHead: { recordCount: 0, historyOffset: 0, chainHash: "" },
          },
        },
        {
          id: "second",
          title: "另一个测试会话",
          agent: "claude",
          repoKey: "local:second",
          copies: [],
          state: {
            lineageId: "second",
            runs: {},
            checkpoints: {},
            historyHead: { recordCount: 0, historyOffset: 0, chainHash: "" },
          },
        },
      ];
    else if (path === "/api/hub/devices")
      body = { devices: [{ id: "device", name: "测试 Runner", online: true }] };
    else if (path === "/api/hub/candidates") body = { candidates: [] };
    else if (path.endsWith("/conversation") && path.includes("/second/"))
      body = {
        authority: "history-only",
        items: [record(1001)],
        oldestSeq: 1001,
        newestSeq: 1001,
        hasEarlier: false,
      };
    else if (path.endsWith("/conversation")) {
      const before = Number(url.searchParams.get("before") ?? "0");
      if (before === 0) {
        state.initialReads++;
        if (options.initialGate) await options.initialGate.promise;
        if (state.failInitial) {
          state.failInitial = false;
          status = 500;
          body = { error: "首次读取失败" };
        } else
          body = {
            authority: "history-only",
            items: Array.from({ length: 128 }, (_, i) => record(133 + i)),
            oldestSeq: 133,
            newestSeq: 260,
            hasEarlier: true,
          };
      } else {
        state.history.push(before);
        state.olderCalls++;
        if (options.historyGate) await options.historyGate.promise;
        if (state.failHistory) {
          state.failHistory = false;
          status = 500;
          body = { error: "历史读取失败" };
        } else if (options.emptyHistory) {
          body = {
            authority: "history-only",
            items: [
              {
                seq: before - 1,
                projection: { recordId: `empty-${before}`, messages: [] },
              },
            ],
            oldestSeq: before - 1,
            newestSeq: before - 1,
            hasEarlier: true,
          };
        } else {
          const start = Math.max(1, before - 128);
          body = {
            authority: "history-only",
            items: Array.from({ length: before - start }, (_, i) =>
              record(start + i),
            ),
            oldestSeq: start,
            newestSeq: before - 1,
            hasEarlier: start > 1,
          };
        }
      }
    } else if (path.endsWith("/live/projection")) {
      const after = Number(url.searchParams.get("after") ?? "0");
      state.live.push(after);
      // Freeze the response before waiting to model a notification about a
      // publication that wasn't included in an already in-flight response.
      const latest = state.latest;
      if (options.liveGate && !state.heldLive) {
        state.heldLive = true;
        await options.liveGate.promise;
      }
      const next = Math.min(latest, after + 128);
      body = {
        authority: "history-only",
        items: Array.from({ length: Math.max(0, next - after) }, (_, i) =>
          record(after + i + 1),
        ),
        next: Math.max(after, next),
        hasMore: next < latest,
      };
    }
    await route
      .fulfill({
        status,
        contentType: "application/json",
        body: JSON.stringify(body),
      })
      .catch(() => {});
  });
  await page.goto(server.url);
  await page.getByRole("button", { name: /长会话最新消息/ }).click();
  await expect(page.getByTestId("hub-chat-view")).toBeVisible();
  return state;
}

async function waitAtLatest(page: Page) {
  await expect(page.getByTestId("hub-chat-message").last()).toContainText(
    "消息 260",
  );
  await expect
    .poll(() =>
      page
        .getByTestId("hub-chat-scroll")
        .evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight),
    )
    .toBeLessThan(5);
}

test("打开长会话默认显示最新消息，没有投影或手动加载按钮", async ({ page }) => {
  const gate = deferred();
  const state = await mount(page, { initialGate: gate });
  await expect(page.getByTestId("hub-chat-view")).toContainText(
    "正在读取最新消息",
  );
  gate.resolve();
  await waitAtLatest(page);
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(128);
  await expect(
    page.getByRole("button", { name: "投影", exact: true }),
  ).toHaveCount(0);
  await expect(
    page.getByRole("button", { name: /加载更多投影|加载更早消息/ }),
  ).toHaveCount(0);
  expect(state.initialReads).toBe(1);
  expect(state.history).toEqual([]);
  expect(state.live.every((after) => after >= 260)).toBe(true);
});

test("上滑自动读取历史，到头停止，原可见消息位置保持", async ({ page }) => {
  const state = await mount(page);
  await waitAtLatest(page);
  const scroll = page.getByTestId("hub-chat-scroll");
  await scrollUp(page, 90);
  await expect.poll(() => state.history.length).toBe(1);
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(256);
  expect(state.history[0]).toBe(133);
  expect(await scroll.evaluate((el) => el.scrollTop)).toBeGreaterThan(1000);
  await scrollUp(page);
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(260);
  await expect(page.getByTestId("hub-chat-history-status")).toHaveText(
    "已到会话开始",
  );
  await scrollUp(page, 20);
  await scrollUp(page, 0);
  expect(state.history).toEqual([133, 5]);
});

test("历史加载中仍接收新回复，重复触顶不重入，锚点不受尾部追加影响", async ({
  page,
}) => {
  const gate = deferred();
  const state = await mount(page, { historyGate: gate });
  await waitAtLatest(page);
  await scrollUp(page, 80);
  await expect.poll(() => state.history.length).toBe(1);
  await scrollUp(page, 60);
  await scrollUp(page, 40);
  expect(state.history).toHaveLength(1);
  const anchor = await page
    .getByTestId("hub-chat-scroll")
    .evaluate((element) => {
      const top = element.getBoundingClientRect().top;
      const row = Array.from(
        element.querySelectorAll<HTMLElement>(
          '[data-testid="hub-chat-message"]',
        ),
      ).find((r) => r.getBoundingClientRect().top >= top);
      return {
        text: row!.textContent!,
        offset: row!.getBoundingClientRect().top - top,
      };
    });
  state.latest = 261;
  await hint(page);
  await expect(page.getByTestId("hub-chat-message").last()).toContainText(
    "消息 261",
  );
  gate.resolve();
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(257);
  const offset = await page
    .getByTestId("hub-chat-scroll")
    .evaluate((element, text) => {
      const row = Array.from(
        element.querySelectorAll<HTMLElement>(
          '[data-testid="hub-chat-message"]',
        ),
      ).find((r) => r.textContent === text)!;
      return (
        row.getBoundingClientRect().top - element.getBoundingClientRect().top
      );
    }, anchor.text);
  expect(Math.abs(offset - anchor.offset)).toBeLessThan(4);
  await page.getByTestId("hub-chat-jump").click();
  await expect
    .poll(() =>
      page
        .getByTestId("hub-chat-scroll")
        .evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight),
    )
    .toBeLessThan(5);
});

test("新消息跨多页时自动追赶，通知在请求中到达不会丢失", async ({ page }) => {
  const gate = deferred();
  const state = await mount(page, { liveGate: gate });
  await waitAtLatest(page);
  await expect.poll(() => state.heldLive).toBe(true);
  state.latest = 940;
  await hint(page);
  gate.resolve();
  await expect(page.getByTestId("hub-chat-message").last()).toContainText(
    "消息 940",
    { timeout: 10000 },
  );
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(808);
  expect(state.history).toEqual([]);
});

test("首次失败重试最新窗口而非从头读，历史失败可再上滑重试", async ({
  page,
}) => {
  const state = await mount(page, { failInitial: true, failHistory: true });
  await expect(page.getByTestId("hub-chat-view")).toContainText("首次读取失败");
  await hint(page);
  await waitAtLatest(page);
  expect(state.initialReads).toBe(2);
  expect(state.live.every((after) => after >= 260)).toBe(true);
  await scrollUp(page, 50);
  await expect(page.getByTestId("hub-chat-history-status")).toContainText(
    "再次上滑重试",
  );
  await scrollUp(page, 20);
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(256);
  expect(state.history).toEqual([133, 133]);
});

test("无正文历史每次上滑最多补读四页，不遍历整段历史", async ({ page }) => {
  const state = await mount(page, { emptyHistory: true });
  await waitAtLatest(page);
  await scrollUp(page, 50);
  await expect.poll(() => state.history.length).toBe(4);
  await expect(page.getByTestId("hub-chat-history-status")).toContainText(
    "向上滚动",
  );
  expect(state.history).toEqual([133, 132, 131, 130]);
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(128);
});

test("切换会话会取消迟到的初始窗口，保持新会话最新位置", async ({ page }) => {
  const gate = deferred();
  const state = await mount(page, { initialGate: gate });
  await expect.poll(() => state.initialReads).toBe(1);
  await page.getByRole("button", { name: /另一个测试会话/ }).click();
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(1);
  await expect(page.getByTestId("hub-chat-message")).toContainText("消息 1001");
  gate.resolve();
  await hint(page);
  await expect(page.getByTestId("hub-chat-sync")).toContainText(
    "已读取最新投影",
  );
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(1);
  await expect(page.getByTestId("hub-chat-message")).toContainText("消息 1001");
});

test("390px 对话默认最新，向上手势自动读取历史且没有横向溢出", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const state = await mount(page);
  await waitAtLatest(page);
  await expect(
    page.getByRole("button", { name: /加载更多投影|加载更早消息/ }),
  ).toHaveCount(0);
  await scrollUp(page, 50);
  await expect.poll(() => state.history.length).toBe(1);
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(256);
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
});
