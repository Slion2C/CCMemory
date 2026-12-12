import { test, expect, type Page } from "@playwright/test";
import {
  buildServerBinary,
  createWorkspace,
  removeWorkspace,
  startServer,
  stopServer,
  type ServerHandle,
  type Workspace,
} from "./helpers";

let workspace: Workspace;
let server: ServerHandle;

type HistoryMessage = {
  role: "user" | "assistant" | "tool" | "system";
  text: string;
  time?: string;
  meta?: Record<string, unknown>;
};

function view(
  options: {
    running?: boolean;
    stopped?: boolean;
    count?: number;
    unknown?: boolean;
    staleUnknown?: boolean;
    transportPolicy?: string;
  } = {},
) {
  const count = options.count ?? 2;
  const runID = options.unknown ? "run-unknown" : "run-one";
  const runs =
    options.running || options.unknown || options.stopped
      ? {
          [runID]: {
            id: runID,
            state: options.unknown
              ? "stop_unknown"
              : options.running
                ? "running"
                : "stopped",
            runtime: {
              deviceId: "dev-a",
              runtimeId: "rt-a",
              generation: 1,
            },
            workspacePath: "D:\\work\\demo",
          },
        }
      : {};
  if (options.staleUnknown) {
    runs["run-old"] = {
      id: "run-old",
      state: "stop_unknown",
      runtime: { deviceId: "dev-a", runtimeId: "rt-old", generation: 1 },
      workspacePath: "D:\\work\\demo",
    };
  }
  return {
    id: "hub-one",
    title: "对话验收会话",
    agent: "codex",
    repoKey: "git:github.com/acme/demo",
    updatedAt: "2026-11-16T10:00:00Z",
    state: {
      lineageId: "hub-one",
      currentRun:
        options.running || options.unknown || options.stopped ? runID : "",
      runs,
      historyHead: { historyOffset: 0, recordCount: count, chainHash: "" },
      lease: undefined,
      ...(options.transportPolicy
        ? { transportPolicy: options.transportPolicy }
        : {}),
    },
    copies: [],
  };
}

type HistoryMock = {
  counts: Record<string, number>;
  setMessages: (messages: HistoryMessage[], count?: number) => void;
  setCount: (count: number) => void;
  setTransportPolicy: (policy?: string) => void;
};

// splitRecords turns the fixture messages into `count` synced records so the
// history endpoint can honour the `after` cursor like the real Hub does.
function splitRecords(messages: HistoryMessage[], count: number): string[] {
  if (count <= 0) return [];
  if (!messages.length)
    return Array.from({ length: count }, () =>
      JSON.stringify({ messages: [] }),
    );
  const per = Math.max(1, Math.ceil(messages.length / count));
  const records: string[] = [];
  for (let index = 0; index < count; index++) {
    records.push(
      JSON.stringify({
        messages: messages.slice(index * per, (index + 1) * per),
      }),
    );
  }
  return records;
}

async function openSession(page: Page) {
  await page.getByRole("button", { name: /对话验收会话/ }).click();
}

/**
 * The session body opens on 终端. Tests that assert the conversation view
 * switch to 对话 explicitly, the same way a user would.
 */
async function openConversation(page: Page) {
  await openSession(page);
  await page.getByRole("button", { name: "对话", exact: true }).click();
}

/** Maintenance controls live behind the ⋯ status-row menu. */
async function openMore(page: Page) {
  await page.getByTestId("hub-more-actions").click();
  await expect(page.getByTestId("hub-more-menu")).toBeVisible();
}

async function mockHub(
  page: Page,
  options: {
    running?: boolean;
    stopped?: boolean;
    count?: number;
    unknown?: boolean;
    staleUnknown?: boolean;
    transportPolicy?: string;
    messages?: HistoryMessage[];
  } = {},
): Promise<HistoryMock> {
  const state = {
    messages:
      options.messages ??
      ([
        { role: "user", text: "第一个问题" },
        { role: "assistant", text: "第一个回答" },
        {
          role: "tool",
          text: "",
          meta: { kind: "tool_call", callId: "call-1", toolName: "exec" },
        },
        {
          role: "tool",
          text: "exec 输出",
          meta: { kind: "tool_result", callId: "call-1" },
        },
        {
          role: "tool",
          text: "",
          meta: { kind: "tool_call", callId: "call-2", toolName: "sleep" },
        },
        {
          role: "tool",
          text: "sleep 输出",
          meta: { kind: "tool_result", callId: "call-2" },
        },
      ] as HistoryMessage[]),
    // One history line may carry several messages; the default fixture is a
    // single synced record so paging advances exactly once.
    count: options.count ?? 1,
    running: options.running,
    stopped: options.stopped,
    unknown: options.unknown,
    staleUnknown: options.staleUnknown,
    transportPolicy: options.transportPolicy,
  };
  const counts: Record<string, number> = {};
  await page.addInitScript(() => {
    class FixtureEventSource extends EventTarget {
      constructor(_url: string) {
        super();
        const holder = window as unknown as { __testStreams?: EventTarget[] };
        holder.__testStreams = [...(holder.__testStreams ?? []), this];
        queueMicrotask(() => this.dispatchEvent(new Event("open")));
      }
      close() {}
    }
    Object.defineProperty(window, "EventSource", {
      configurable: true,
      value: FixtureEventSource,
    });
  });
  await page.route("**/api/**", async (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    counts[path] = (counts[path] ?? 0) + 1;
    let body: unknown = {};
    if (path === "/api/auth/status") {
      body = {
        mode: "hub",
        authenticated: true,
        admin: true,
        allowedRepos: ["*"],
      };
    } else if (path === "/api/hub/sessions") {
      body = [
        view({
          running: state.running,
          stopped: state.stopped,
          count: state.count,
          unknown: state.unknown,
          staleUnknown: state.staleUnknown,
          transportPolicy: state.transportPolicy,
        }),
      ];
    } else if (path === "/api/hub/devices") {
      body = {
        devices: [
          { id: "dev-a", name: "MIBOOK", status: "active", online: true },
        ],
      };
    } else if (path === "/api/hub/candidates") {
      body = { candidates: [] };
    } else if (path === "/api/hub/projects") {
      body = { projects: {}, workspaces: {} };
    } else if (path.includes("/history")) {
      const after = Number(url.searchParams.get("after") ?? 0);
      body = { lines: splitRecords(state.messages, state.count).slice(after) };
    }
    await route.fulfill({ json: body });
  });
  return {
    counts,
    setMessages: (messages, count) => {
      state.messages = messages;
      state.count = count ?? messages.length;
    },
    setCount: (count) => {
      state.count = count;
    },
    setTransportPolicy: (policy) => {
      state.transportPolicy = policy;
    },
  };
}

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("hub-conversation-ui-");
  server = await startServer({ workspace });
});

test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

test("默认终端页签，切换对话后把规范历史渲染为对话", async ({ page }) => {
  await mockHub(page, { running: false });
  await page.goto(server.url);
  await openSession(page);

  // Opening a session lands on 终端; a stopped session has no live PTY yet.
  await expect(
    page.getByRole("button", { name: "终端", exact: true }),
  ).toHaveAttribute("aria-pressed", "true");
  await expect(page.locator(".hub-terminal-empty")).toContainText(
    "终端尚未启动",
  );

  await page.getByRole("button", { name: "对话", exact: true }).click();
  const conversation = page.getByRole("region", { name: "对话" });
  await expect(conversation).toBeVisible();
  await expect(
    page.getByRole("button", { name: "对话", exact: true }),
  ).toHaveAttribute("aria-pressed", "true");
  await expect(conversation).toContainText("第一个问题");
  await expect(conversation).toContainText("第一个回答");

  const group = conversation.getByTestId("hub-tool-group");
  await expect(group).toHaveCount(1);
  await expect(group).toContainText("工具调用 · 2 次");
  await expect(group).toContainText("exec ×1 · sleep ×1");
  await expect(group.getByTestId("chat-tool")).toHaveCount(0);
  await expect(group.getByTestId("hub-tool-toggle")).toHaveAttribute(
    "aria-expanded",
    "false",
  );
  await group.getByTestId("hub-tool-toggle").click();
  await expect(group.getByTestId("chat-tool")).toHaveCount(2);
  await expect(group).toContainText("exec");
  await expect(group).toContainText("sleep");

  await page.getByRole("button", { name: "终端", exact: true }).click();
  await expect(conversation).toHaveCount(0);
  await expect(
    page.getByRole("button", { name: "终端", exact: true }),
  ).toHaveAttribute("aria-pressed", "true");

  await page.getByRole("button", { name: "历史", exact: true }).click();
  await expect(page.getByRole("heading", { name: "规范历史" })).toBeVisible();
  await expect(page.getByText("第一个回答")).toBeVisible();

  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(page.getByRole("region", { name: "对话" })).toBeVisible();
});

test("运行中的对话显示终端入口", async ({ page }) => {
  await mockHub(page, { running: true });
  await page.goto(server.url);
  await openConversation(page);
  const conversation = page.getByRole("region", { name: "对话" });
  await expect(conversation).toContainText("正在运行 · 打开终端");
  await conversation
    .getByRole("button", { name: "正在运行 · 打开终端", exact: true })
    .click();
  await expect(
    page.getByRole("button", { name: "终端", exact: true }),
  ).toHaveAttribute("aria-pressed", "true");
});

test("规范历史默认折叠长文本和工具调用", async ({ page }) => {
  const longText = Array.from(
    { length: 20 },
    (_, index) => `第 ${index + 1} 行历史内容`,
  ).join("\n");
  await mockHub(page, {
    messages: [
      { role: "assistant", text: longText },
      {
        role: "tool",
        text: "",
        meta: { kind: "tool_call", callId: "fold-call", toolName: "exec" },
      },
      {
        role: "tool",
        text: "折叠工具输出",
        meta: { kind: "tool_result", callId: "fold-call" },
      },
    ],
  });
  await page.goto(server.url);
  await openConversation(page);
  await page.getByRole("button", { name: "历史", exact: true }).click();
  const expand = page.getByRole("button", { name: /展开全文/ });
  await expect(expand).toBeVisible();
  await expect(page.getByText("第 20 行历史内容")).toHaveCount(0);
  await expand.click();
  await expect(page.getByText("第 20 行历史内容")).toBeVisible();

  const tools = page.locator("details.hub-history-tools");
  await expect(tools).toContainText("工具调用 · 1 次");
  await expect(tools).not.toHaveAttribute("open", "");
  await tools.locator("summary").click();
  await expect(tools).toContainText("折叠工具输出");
});

test("没有规范历史时显示空态", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0, running: true });
  await page.goto(server.url);
  await openConversation(page);
  const conversation = page.getByRole("region", { name: "对话" });
  await expect(conversation).toContainText("目前尚无信息，请输入开始");
  await expect(conversation).toContainText("无需先打开终端");
  await expect(
    page.getByPlaceholder(
      "输入第一句话开始会话，Enter 发送，Shift+Enter 换行；可拖入或粘贴图片",
    ),
  ).toBeVisible();
});

test("会话卡片三点菜单提供原位置启动", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0 });
  await page.goto(server.url);
  const card = page.getByTestId("hub-session-card").first();
  await card.getByTestId("hub-session-menu-trigger").click();
  const menu = page.getByTestId("hub-session-menu");
  await expect(menu).toBeVisible();
  await expect(
    menu.getByRole("menuitem", { name: "原位置启动" }),
  ).toBeVisible();
  await expect(menu.getByRole("menuitem", { name: "打开会话" })).toBeVisible();
});

test("会话操作为一行，启动设置与交接只在模态框内", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0 });
  await page.goto(server.url);
  await openConversation(page);
  const bar = page.getByTestId("hub-ops-bar");
  const tabs = page.locator(".panel-tabs");
  await expect(bar).toBeVisible();
  const barBox = await bar.boundingBox();
  const tabsBox = await tabs.boundingBox();
  expect(barBox!.y).toBeLessThan(tabsBox!.y);
  // The inline launch card is gone; it only exists in the settings modal.
  await expect(page.getByTestId("hub-start-panel")).toHaveCount(0);
  await expect(page.getByRole("region", { name: "跨 Agent 交接" })).toHaveCount(
    0,
  );

  await page.getByRole("button", { name: "历史", exact: true }).click();
  const history = page.getByTestId("hub-history-panel");
  await expect(history).toBeVisible();
  await expect(
    history.getByRole("heading", { name: "规范历史" }),
  ).toBeVisible();
  await expect(
    history.getByRole("combobox", { name: "执行 Runner" }),
  ).toHaveCount(0);

  await page.getByRole("button", { name: "对话", exact: true }).click();
  await openMore(page);
  await page.getByTestId("hub-ops-settings").click();
  const dialog = page.getByRole("dialog", { name: "会话操作设置" });
  await expect(dialog).toBeVisible();
  await expect(dialog.getByTestId("hub-start-panel")).toBeVisible();
  await expect(dialog.getByRole("region", { name: "跨 Agent 交接" })).toBeVisible();
});

test("停止状态未知时提示原因且确认后恢复按钮可用", async ({ page }) => {
  await mockHub(page, { unknown: true, messages: [], count: 0 });
  await page.goto(server.url);
  await openConversation(page);
  await expect(page.getByText("停止状态未知，不能直接再次启动")).toBeVisible();
  await page.getByRole("button", { name: "去确认异常恢复" }).click();
  const recovery = page.getByRole("dialog", { name: "异常恢复" });
  await expect(recovery).toBeVisible();
  await recovery
    .getByRole("combobox", { name: "恢复目标 Runner" })
    .selectOption("dev-a");
  await recovery.getByRole("checkbox").check();
  await expect(
    recovery.getByRole("button", { name: "确认恢复到所选 Runner" }),
  ).toBeEnabled();
});

test("恢复后的当前运行不再显示历史 stop_unknown 提示", async ({ page }) => {
  await mockHub(page, {
    running: true,
    staleUnknown: true,
    messages: [],
    count: 0,
  });
  await page.goto(server.url);
  await openConversation(page);
  await expect(page.getByText("停止状态未知，不能直接再次启动")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "停止运行" })).toBeVisible();
});

test("运行中不显示会话操作，默认进入终端", async ({ page }) => {
  await mockHub(page, { running: true, count: 1 });
  await page.goto(server.url);
  await openSession(page);
  await expect(page.locator("details.hub-ops")).toHaveCount(0);
  await expect(
    page.getByRole("button", { name: "终端", exact: true }),
  ).toHaveAttribute("aria-pressed", "true");

  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(
    page.getByRole("button", { name: /正在运行 · 打开终端/ }),
  ).toBeVisible();
});

test("390px 下对话与页签不产生横向溢出", async ({ page }) => {
  await mockHub(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(server.url);
  await openConversation(page);
  await expect(
    page.getByRole("button", { name: "对话", exact: true }),
  ).toBeVisible();
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth > window.innerWidth,
  );
  expect(overflow).toBe(false);
});

test("390px 对话有界内滚动到底，侧栏折叠且状态栏不横向溢出", async ({
  page,
}) => {
  const messages = Array.from({ length: 30 }, (_, index) => ({
    role: "assistant" as const,
    text: `第 ${index + 1} 段历史\n第二行内容`,
  }));
  await mockHub(page, { running: true, messages, count: 30 });
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(server.url);
  await openConversation(page);

  const conversation = page.getByRole("region", { name: "对话" });
  await expect(conversation).toContainText("第 30 段历史");
  const scroll = conversation.locator(".hub-conversation-scroll");
  // scrollToBottom only works while the region itself overflows: unbounded
  // `max-height: none` made scrollHeight === clientHeight with scrollTop 0.
  await expect
    .poll(() => scroll.evaluate((el) => el.scrollTop))
    .toBeGreaterThan(0);
  const metrics = await scroll.evaluate((el) => {
    const style = getComputedStyle(el);
    return {
      height: style.height,
      maxHeight: style.maxHeight,
      overflowY: style.overflowY,
      scrollHeight: el.scrollHeight,
      clientHeight: el.clientHeight,
      scrollTop: el.scrollTop,
    };
  });
  // The conversation viewport is explicitly sized (not max-height only), so the
  // composer below it keeps the same position regardless of message count.
  expect(metrics.height).not.toBe("auto");
  expect(metrics.maxHeight).toBe("none");
  expect(metrics.overflowY).toBe("auto");
  expect(metrics.scrollHeight).toBeGreaterThan(metrics.clientHeight);
  expect(metrics.scrollTop).toBeGreaterThan(0);

  const composer = page.getByTestId("hub-composer");
  await expect(composer).toBeVisible();
  const composerBox = (await composer.boundingBox())!;
  const scrollBox = (await scroll.boundingBox())!;
  expect(scrollBox.y + scrollBox.height).toBeLessThanOrEqual(composerBox.y + 1);

  // A selected session collapses the sidebar to a compact bar; tapping it
  // re-opens the list, and the sidebar's own control collapses it again.
  const sidebar = page.locator(".hub-sidebar");
  const navToggle = page.getByTestId("hub-mobile-nav-toggle");
  await expect(sidebar).toBeHidden();
  await expect(navToggle).toBeVisible();
  await expect(navToggle).toContainText("对话验收会话");
  await expect(navToggle).toHaveAttribute("aria-expanded", "false");
  await navToggle.click();
  await expect(sidebar).toBeVisible();
  await page.getByTestId("hub-mobile-nav-collapse").click();
  await expect(sidebar).toBeHidden();

  const statusActions = page.locator(".hub-session-status-actions");
  await expect(statusActions).toBeVisible();
  const wrapped = await statusActions.evaluate((el) => {
    const style = getComputedStyle(el);
    return {
      flexWrap: style.flexWrap,
      scrollWidth: el.scrollWidth,
      clientWidth: el.clientWidth,
    };
  });
  expect(wrapped.flexWrap).toBe("wrap");
  expect(wrapped.scrollWidth).toBeLessThanOrEqual(wrapped.clientWidth + 1);
  expect(
    await page
      .getByTestId("hub-composer-input")
      .evaluate((el) => getComputedStyle(el).minWidth),
  ).toBe("0px");
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
});

async function signalHistory(page: Page) {
  await page.evaluate(() =>
    window.dispatchEvent(
      new CustomEvent("agentrepo-change", { detail: "history" }),
    ),
  );
}

test("connect-only 会话显示仅连接模式徽标、说明并可切到终端", async ({
  page,
}) => {
  await mockHub(page, {
    messages: [],
    count: 0,
    transportPolicy: "connect-only",
  });
  await page.goto(server.url);
  await openConversation(page);

  const banner = page.getByTestId("hub-connect-only");
  await expect(banner).toBeVisible();
  await expect(banner).toContainText("仅连接模式");
  await expect(banner).toContainText("不向 Hub 上传对话历史与检查点");
  const notice = page.getByTestId("hub-connect-only-notice");
  await expect(notice).toBeVisible();
  await expect(notice).toContainText("仅连接模式");
  await expect(
    page.getByRole("button", { name: "切换到终端", exact: true }),
  ).toHaveCount(2);

  await banner.getByRole("button", { name: "切换到终端" }).click();
  await expect(
    page.getByRole("button", { name: "终端", exact: true }),
  ).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByRole("region", { name: "对话" })).toHaveCount(0);
});

test("历史增量只拉取新增尾部记录，不重复不重排", async ({ page }) => {
  const hub = await mockHub(page, {
    messages: [
      { role: "user", text: "第一条" },
      { role: "assistant", text: "第二条" },
    ],
    count: 2,
  });
  const cursorRequests: number[] = [];
  page.on("request", (request) => {
    const url = new URL(request.url());
    if (url.pathname.includes("/history"))
      cursorRequests.push(Number(url.searchParams.get("after") ?? 0));
  });
  await page.goto(server.url);
  await openConversation(page);
  const conversation = page.getByRole("region", { name: "对话" });
  await expect(conversation).toContainText("第二条");
  await expect.poll(() => cursorRequests).toEqual([0]);

  hub.setMessages(
    [
      { role: "user", text: "第一条" },
      { role: "assistant", text: "第二条" },
      { role: "assistant", text: "第三条" },
    ],
    3,
  );
  await signalHistory(page);
  await expect(conversation).toContainText("第三条");
  // Only the records after the loaded cursor are requested; the window is
  // appended instead of being re-read in full.
  await expect.poll(() => cursorRequests).toEqual([0, 2]);
  await expect(conversation.getByText("第一条", { exact: true })).toHaveCount(
    1,
  );
  await expect(conversation.getByText("第二条", { exact: true })).toHaveCount(
    1,
  );
  await expect(conversation.getByText("第三条", { exact: true })).toHaveCount(
    1,
  );
});

test("后台历史同步不会折叠用户正在操作的面板", async ({ page }) => {
  const hub = await mockHub(page, {
    messages: [
      { role: "user", text: "第一条" },
      { role: "assistant", text: "第二条" },
    ],
    count: 2,
  });
  await page.goto(server.url);
  await openConversation(page);
  await expect(page.getByTestId("hub-ops-bar")).toBeVisible();
  await openMore(page);
  await page.getByTestId("hub-ops-settings").click();
  const dialog = page.getByRole("dialog", { name: "会话操作设置" });
  await expect(dialog).toBeVisible();
  await expect(dialog.getByTestId("hub-start-panel")).toBeVisible();

  hub.setMessages(
    [
      { role: "user", text: "第一条" },
      { role: "assistant", text: "第二条" },
      { role: "assistant", text: "第三条" },
    ],
    3,
  );
  await signalHistory(page);
  await expect(
    page
      .getByRole("region", { name: "对话" })
      .getByText("第三条", { exact: true }),
  ).toBeVisible();
  // A background record-count update must leave the open modal untouched.
  await expect(dialog).toBeVisible();
  await expect(dialog.getByTestId("hub-start-panel")).toBeVisible();
});

test("交接确认按钮使用目标交接的 Agent 名称，而不是表单状态", async ({
  page,
}) => {
  await mockHub(page, { messages: [], count: 0 });
  const handoff = {
    id: "handoff-one",
    status: "summary_ready",
    active: true,
    cancellable: true,
    attempt: 1,
    sourceLineageId: "hub-one",
    sourceAgent: "unknown",
    sourceDeviceId: "dev-a",
    targetAgent: "claude",
    targetDeviceId: "dev-a",
    targetCwd: "D:/target",
    summaryBytes: 12,
    summaryTokensEstimated: 3,
    skillVersion: "summary-v1",
    redactionRuleVersion: "r1",
    redactionCount: 0,
    createdAt: "2026-11-16T10:00:00Z",
    updatedAt: "2026-11-16T10:01:00Z",
  };
  await page.route("**/api/hub/handoffs**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith("/summary")) {
      await route.fulfill({
        json: {
          summary: {
            sha256: "a".repeat(64),
            bytes: 12,
            tokensEstimated: 3,
            skillVersion: "summary-v1",
            redactionRuleVersion: "r1",
            redactionCount: 0,
          },
          body: "交接摘要正文",
        },
      });
      return;
    }
    if (path === "/api/hub/handoffs") {
      await route.fulfill({ json: [handoff] });
      return;
    }
    await route.fulfill({ json: handoff });
  });
  // An unknown source Agent offers both targets, so the form defaults to Codex
  // while the already-created handoff is targeting Claude.
  await page.route("**/api/hub/sessions", (route) =>
    route.fulfill({
      json: [{ ...view({ messages: [], count: 0 }), agent: "" }],
    }),
  );
  await page.goto(server.url);
  await openConversation(page);
  await openMore(page);
  await page.getByTestId("hub-ops-settings").click();
  await expect(page.getByTestId("handoff-confirm")).toHaveText(
    "确认并创建 Claude Code 会话",
  );
});

test("重新尝试启动回退到原运行 Runner 而不是发送空设备", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0, stopped: true });
  await page.goto(server.url);
  await openConversation(page);
  await openMore(page);
  await page.getByTestId("hub-open-tools").click();
  const retry = page.getByTestId("hub-retry-start");
  await expect(retry).toBeEnabled();
  const command = page.waitForRequest(
    (request) =>
      request.url().endsWith("/commands") && request.method() === "POST",
  );
  await retry.click();
  expect((await command).postDataJSON()).toMatchObject({
    action: "start",
    deviceId: "dev-a",
  });
});

test("重新尝试启动复用已记录的原工作区而不是新建工作区", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0, stopped: true });
  const base = view({ messages: [], count: 0, stopped: true });
  const withWorkspace = {
    ...base,
    state: {
      ...base.state,
      deviceWorkspaces: { "dev-a": "D:\\work\\demo" },
      workspaceBindings: {},
      deviceCopies: { "dev-a": "copy-a" },
    },
  };
  await page.route("**/api/hub/sessions", (route) =>
    route.fulfill({ json: [withWorkspace] }),
  );
  await page.goto(server.url);
  await openConversation(page);
  await openMore(page);
  await page.getByTestId("hub-open-tools").click();
  const retry = page.getByTestId("hub-retry-start");
  await expect(retry).toBeEnabled();
  const command = page.waitForRequest(
    (request) =>
      request.url().endsWith("/commands") && request.method() === "POST",
  );
  await retry.click();
  const body = (await command).postDataJSON();
  expect(body).toMatchObject({ action: "start", deviceId: "dev-a" });
  // The recorded directory is reused; a retry must not ask for a fresh
  // workspace (that path needs a checkpoint the session may not have).
  expect(body.createWorkspace).not.toBe(true);
});

test("无可用 Runner 时禁用重新尝试启动并引导展开启动设置", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0 });
  const base = view({ messages: [], count: 0, stopped: true });
  const noTarget = {
    ...base,
    state: {
      ...base.state,
      runs: {
        "run-one": {
          ...base.state.runs["run-one"],
          runtime: { deviceId: "", runtimeId: "", generation: 1 },
        },
      },
    },
  };
  await page.route("**/api/hub/sessions", (route) =>
    route.fulfill({ json: [noTarget] }),
  );
  await page.goto(server.url);
  await openConversation(page);
  await openMore(page);
  await page.getByTestId("hub-open-tools").click();
  const retry = page.getByTestId("hub-retry-start");
  await expect(retry).toBeDisabled();
  const hint = page.getByTestId("hub-retry-start-hint");
  await expect(hint).toContainText("暂无可用执行 Runner");
  await hint.getByRole("button", { name: "展开启动设置" }).click();
  await expect(page.getByTestId("hub-start-panel")).toBeVisible();
});

test("新会话打开时不预选 Runner，选择前无法启动", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0 });
  await page.goto(server.url);
  await openConversation(page);
  await openMore(page);
  await page.getByTestId("hub-ops-settings").click();
  await expect(page.getByTestId("hub-start-panel")).toBeVisible();
  const runner = page.getByRole("combobox", { name: "执行 Runner" });
  await expect(runner).toHaveValue("");
  const start = page.getByRole("button", { name: "在所选 Runner 启动" });
  await expect(start).toBeDisabled();
  await expect(page.getByTestId("hub-start-hint")).toContainText(
    "请先选择执行 Runner",
  );
  await runner.selectOption("dev-a");
  // A new session has no recorded workspace: the start must name one.
  await expect(start).toBeDisabled();
  await page.getByPlaceholder("例如 D:\\projects\\repo").fill("D:\\work\\demo");
  await expect(start).toBeEnabled();
  await expect(page.getByTestId("hub-start-hint")).toHaveCount(0);
});

test("停止状态未知时重新尝试启动禁用并引导异常恢复", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0, unknown: true });
  await page.goto(server.url);
  await openConversation(page);
  await openMore(page);
  await page.getByTestId("hub-open-tools").click();
  await expect(page.getByTestId("hub-retry-start")).toBeDisabled();
  await expect(page.getByTestId("hub-retry-start-hint")).toContainText(
    "停止状态未知",
  );
});

test("同设备异常恢复弹窗默认选中旧设备并预勾风险确认", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0, unknown: true });
  await page.goto(server.url);
  await openConversation(page);
  await page.getByRole("button", { name: "去确认异常恢复" }).click();
  const dialog = page.getByRole("dialog", { name: "异常恢复" });
  await expect(dialog.getByLabel("恢复目标 Runner")).toHaveValue("dev-a");
  await expect(
    dialog.getByRole("checkbox", {
      name: /我确认接受旧执行者可能仍存在/,
    }),
  ).toBeChecked();
  await expect(
    dialog.getByRole("button", { name: "确认恢复到所选 Runner" }),
  ).toBeEnabled();
  const command = page.waitForRequest(
    (request) =>
      request.url().endsWith("/commands") && request.method() === "POST",
  );
  await dialog.getByRole("button", { name: "确认恢复到所选 Runner" }).click();
  expect((await command).postDataJSON()).toMatchObject({
    action: "start",
    deviceId: "dev-a",
    recoveryConfirmed: true,
  });
});

test("等待 Agent 回复时显示 CLI 加载动画", async ({ page }) => {
  await mockHub(page, {
    running: true,
    messages: [{ role: "user", text: "等待回答的问题" }],
  });
  await page.goto(server.url);
  await openConversation(page);
  const activity = page.getByTestId("hub-activity");
  await expect(activity).toBeVisible();
  await expect(activity).toContainText("思考中…");
  await expect(activity.locator(".activity-spinner")).toBeVisible();
});

test("收到 Agent 回复后 CLI 加载动画消失", async ({ page }) => {
  await mockHub(page, {
    running: true,
    messages: [
      { role: "user", text: "已经回答的问题" },
      { role: "assistant", text: "回答内容" },
    ],
  });
  await page.goto(server.url);
  await openConversation(page);
  await expect(page.getByTestId("hub-activity")).toHaveCount(0);
});

test("首句启动时立即回显并显示启动动画", async ({ page }) => {
  await mockHub(page, { running: false, messages: [], count: 0 });
  await page.goto(server.url);
  await openConversation(page);
  await page
    .getByPlaceholder("输入第一句话，发送后启动会话")
    .fill("第一句话");
  await page.getByTestId("hub-first-prompt-send").click();
  await expect(page.getByTestId("hub-pending-turn")).toContainText("第一句话");
  await expect(page.getByTestId("hub-activity")).toContainText("正在启动…");
  await expect(
    page.getByPlaceholder("输入第一句话，发送后启动会话"),
  ).toBeDisabled();
});

test("重新打开会话时默认使用上一次的启动配置", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0 });
  await page.goto(server.url);
  await openConversation(page);
  await openMore(page);
  await page.getByTestId("hub-ops-settings").click();
  const dialog = page.getByRole("dialog", { name: "会话操作设置" });
  await dialog
    .getByRole("combobox", { name: "执行 Runner" })
    .selectOption("dev-a");
  await dialog
    .getByRole("combobox", { name: "会话工作区" })
    .selectOption("manual");
  await dialog.getByPlaceholder("例如 D:\\projects\\repo").fill("D:\\work\\demo");
  await dialog.getByRole("button", { name: "取消" }).click();

  // A reload clears component state but not the remembered configuration.
  await page.reload();
  await openConversation(page);
  await expect(page.getByTestId("hub-ops-summary")).toContainText(
    "MIBOOK · 指定本地仓库",
  );
  await openMore(page);
  await page.getByTestId("hub-ops-settings").click();
  const reopened = page.getByRole("dialog", { name: "会话操作设置" });
  await expect(
    reopened.getByRole("combobox", { name: "执行 Runner" }),
  ).toHaveValue("dev-a");
  await expect(
    reopened.getByRole("combobox", { name: "会话工作区" }),
  ).toHaveValue("manual");
  await expect(reopened.getByPlaceholder("例如 D:\\projects\\repo")).toHaveValue(
    "D:\\work\\demo",
  );
});

test("非 Git 工作区提示并可通过向导初始化 Git", async ({ page }) => {
  await mockHub(page, { stopped: true, count: 0 });
  const session = view({ stopped: true, count: 0 });
  session.state.deviceWorkspaces = { "dev-a": "D:/work/demo" };
  session.state.workspaceBindings = { "dev-a": "ws-dir" };
  await page.route("**/api/hub/sessions", (route) =>
    route.fulfill({ json: [session] }),
  );
  await page.route("**/api/hub/devices", (route) =>
    route.fulfill({
      json: {
        devices: [
          {
            id: "dev-a",
            name: "MIBOOK",
            status: "active",
            online: true,
            os: "windows",
            capabilities: { agents: [] },
          },
        ],
      },
    }),
  );
  await page.route("**/api/hub/projects", (route) =>
    route.fulfill({
      json: {
        projects: {},
        workspaces: {
          "ws-dir": {
            id: "ws-dir",
            projectId: "",
            deviceId: "dev-a",
            path: "D:/work/demo",
            kind: "directory",
            status: "available",
            dirty: false,
            observedAt: "2026-12-12T00:00:00Z",
          },
        },
      },
    }),
  );
  let executed: Record<string, unknown> | null = null;
  await page.route("**/api/hub/devices/dev-a/workspace/init", async (route) => {
    const body = route.request().postDataJSON() as Record<string, unknown>;
    if (body.mode === "execute") {
      executed = body;
      await route.fulfill({
        json: {
          requestId: "r2",
          commit: "a".repeat(40),
          branchResult: "main",
        },
      });
      return;
    }
    await route.fulfill({
      json: {
        requestId: "r1",
        files: 2,
        totalBytes: 42,
        excluded: [".env (sensitive-env)", "node_modules (cache)"],
      },
    });
  });
  const command = page.waitForRequest(
    (request) =>
      request.url().endsWith("/api/hub/sessions/hub-one/commands") &&
      request.method() === "POST",
  );
  await page.goto(server.url);
  await page.getByRole("button", { name: /对话验收会话/ }).click();
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await page.getByTestId("hub-git-init").click();
  const dialog = page.getByRole("dialog", { name: "初始化 Git 仓库" });
  await expect(dialog).toContainText("将纳入");
  await expect(dialog).toContainText(".env (sensitive-env)");
  await dialog.getByRole("button", { name: "初始化 Git", exact: true }).click();
  await expect(dialog).toContainText("Git 仓库已初始化");
  expect(executed).toMatchObject({
    path: "D:/work/demo",
    mode: "execute",
    branch: "main",
  });
  expect((await command).postDataJSON()).toMatchObject({
    action: "checkpoint",
    deviceId: "dev-a",
  });
});

test("空项目可独立创建并直接打开概览", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0 });
  let created: Record<string, unknown> | undefined;
  let projects: Record<string, unknown> = {};
  await page.route("**/api/hub/projects", async (route) => {
    if (route.request().method() === "POST") {
      created = route.request().postDataJSON();
      const project = {
        id: "project-new",
        name: String(created?.name ?? "项目"),
        repoKeys: [],
        defaults: {},
        origin: "explicit",
      };
      projects = { [project.id]: project };
      await route.fulfill({ json: project });
      return;
    }
    await route.fulfill({
      json: { projects, workspaces: {} },
    });
  });
  await page.goto(server.url);
  await page.getByRole("button", { name: "项目与工作区" }).click();
  await page.getByRole("button", { name: "新建项目" }).click();
  await page.getByLabel("项目名称").fill("minigame");
  await page.getByRole("button", { name: "创建项目" }).click();
  expect(created).toEqual({ name: "minigame" });
  await expect(
    page.getByRole("heading", { name: "minigame" }),
  ).toBeVisible();
});

test("删除项目时提供删除会话与 Runner 工作区的选项", async ({ page }) => {
  await mockHub(page, { stopped: true, count: 0 });
  const project = {
    id: "project-demo",
    name: "minigame",
    repoKeys: ["local:dev-a:demo"],
    defaults: {},
    origin: "explicit",
  };
  const workspace = {
    id: "ws-a",
    projectId: project.id,
    deviceId: "dev-a",
    path: "E:/minigame",
    kind: "directory",
    status: "available",
    dirty: false,
    observedAt: "2026-12-12T00:00:00Z",
  };
  const base = view({ stopped: true, count: 0 });
  const session = {
    ...base,
    state: { ...base.state, projectId: project.id },
  };
  let deleted: Record<string, unknown> | undefined;
  await page.route("**/api/hub/sessions", (route) =>
    route.fulfill({ json: [session] }),
  );
  await page.route(/\/api\/hub\/projects(?:\/[^/]+)?$/, async (route) => {
    if (route.request().method() === "DELETE") {
      deleted = route.request().postDataJSON();
      await route.fulfill({
        json: { projectId: project.id, deleted: [] },
      });
      return;
    }
    await route.fulfill({
      json: {
        projects: { [project.id]: project },
        workspaces: { [workspace.id]: workspace },
      },
    });
  });
  await page.goto(server.url);
  await page.getByRole("button", { name: "项目与工作区" }).click();
  await page.locator(".project-card").filter({ hasText: "minigame" }).click();
  await page.getByRole("button", { name: "删除项目" }).click();
  await page.getByTestId("project-delete-sessions").check();
  await page.getByTestId("project-delete-files").check();
  await page.getByRole("button", { name: "确认删除项目" }).click();
  expect(deleted).toEqual({
    deleteSessions: true,
    targetProjectId: "",
    deleteWorkspaceFiles: true,
  });
});

test("在项目中新建会话并直接启动", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0 });
  const project = {
    id: "project-demo",
    name: "minigame",
    repoKeys: ["local:dev-a:demo"],
    defaults: { "dev-a": "ws-a" },
    origin: "explicit",
  };
  const workspace = {
    id: "ws-a",
    projectId: project.id,
    deviceId: "dev-a",
    path: "E:/minigame",
    kind: "directory",
    status: "available",
    dirty: false,
    observedAt: "2026-12-12T00:00:00Z",
  };
  let created: Record<string, unknown> | undefined;
  let command: Record<string, unknown> | undefined;
  await page.route("**/api/hub/sessions", async (route) => {
    if (route.request().method() === "POST") {
      created = route.request().postDataJSON();
      await route.fulfill({ json: { id: created?.id } });
      return;
    }
    await route.fulfill({ json: [] });
  });
  await page.route(/\/api\/hub\/sessions\/[^/]+\/commands$/, async (route) => {
    command = route.request().postDataJSON();
    await route.fulfill({ json: { id: command?.requestId, state: "pending" } });
  });
  await page.route("**/api/hub/projects", (route) =>
    route.fulfill({
      json: {
        projects: { [project.id]: project },
        workspaces: { [workspace.id]: workspace },
      },
    }),
  );
  await page.goto(server.url);
  await page.getByRole("button", { name: "项目与工作区" }).click();
  await page.locator(".project-card").filter({ hasText: "minigame" }).click();
  await page.getByRole("button", { name: "在项目中新建会话并运行" }).click();
  const dialog = page.getByRole("dialog", { name: "在项目中新建会话并运行" });
  await dialog.getByLabel("标题").fill("run hello");
  await expect(dialog.getByLabel("执行 Runner")).toHaveValue("dev-a");
  await expect(dialog.getByLabel("工作区")).toHaveValue("ws-a");
  await dialog.getByRole("button", { name: "创建并运行" }).click();
  await expect.poll(() => created).toMatchObject({
    title: "run hello",
    projectId: project.id,
  });
  await expect.poll(() => command).toMatchObject({
    action: "start",
    deviceId: "dev-a",
    workspaceId: "ws-a",
    workspaceMode: "existing",
  });
});
