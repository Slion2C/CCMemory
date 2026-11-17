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
    count?: number;
    unknown?: boolean;
    staleUnknown?: boolean;
  } = {},
) {
  const count = options.count ?? 2;
  const runID = options.unknown ? "run-unknown" : "run-one";
  const runs =
    options.running || options.unknown
      ? {
          [runID]: {
            id: runID,
            state: options.unknown ? "stop_unknown" : "running",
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
      currentRun: options.running ? runID : options.unknown ? runID : "",
      runs,
      historyHead: { historyOffset: 0, recordCount: count, chainHash: "" },
      lease: undefined,
    },
    copies: [],
  };
}

async function mockHub(
  page: Page,
  options: {
    running?: boolean;
    count?: number;
    unknown?: boolean;
    staleUnknown?: boolean;
    messages?: HistoryMessage[];
  } = {},
) {
  const messages =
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
    ] as HistoryMessage[]);
  // One history line may carry several messages; the mock returns them as a
  // single synced record so paging advances exactly once.
  const count = options.count ?? 1;
  await page.addInitScript(() => {
    class FixtureEventSource extends EventTarget {
      constructor(_url: string) {
        super();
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
    const path = new URL(route.request().url()).pathname;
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
          running: options.running,
          count,
          unknown: options.unknown,
          staleUnknown: options.staleUnknown,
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
      body = {
        lines: count === 0 ? [] : [JSON.stringify({ messages })],
      };
    }
    await route.fulfill({ json: body });
  });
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

test("默认对话页签把规范历史渲染为对话，并可切换其他页签", async ({ page }) => {
  await mockHub(page, { running: false });
  await page.goto(server.url);
  await page.getByRole("button", { name: /对话验收会话/ }).click();

  const conversation = page.getByRole("region", { name: "对话" });
  await expect(conversation).toBeVisible();
  await expect(
    page.getByRole("button", { name: "对话", exact: true }),
  ).toHaveAttribute("aria-pressed", "true");
  await expect(conversation).toContainText("第一个问题");
  await expect(conversation).toContainText("第一个回答");
  await expect(conversation).toContainText("来自 Hub 规范历史");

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
  await page.getByRole("button", { name: /对话验收会话/ }).click();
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
  await page.getByRole("button", { name: /对话验收会话/ }).click();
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
  await mockHub(page, { messages: [], count: 0 });
  await page.goto(server.url);
  await page.getByRole("button", { name: /对话验收会话/ }).click();
  const conversation = page.getByRole("region", { name: "对话" });
  await expect(conversation).toContainText("暂无已同步对话");
});

test("启动卡位于页签上方，历史区内部不重复启动选项", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0 });
  await page.goto(server.url);
  await page.getByRole("button", { name: /对话验收会话/ }).click();
  const start = page.getByTestId("hub-start-panel");
  const tabs = page.locator(".panel-tabs");
  await expect(start).toBeVisible();
  const startBox = await start.boundingBox();
  const tabsBox = await tabs.boundingBox();
  expect(startBox!.y).toBeLessThan(tabsBox!.y);

  await page.getByRole("button", { name: "历史", exact: true }).click();
  await expect(page.getByTestId("history-subtab-canonical")).toHaveAttribute(
    "aria-pressed",
    "true",
  );
  // The launch card is global, but never duplicated inside the history panel.
  await expect(start).toBeVisible();
  await expect(
    page
      .getByTestId("hub-history-panel")
      .getByRole("combobox", { name: "执行 Runner" }),
  ).toHaveCount(0);
  await expect(page.getByRole("region", { name: "跨 Agent 交接" })).toHaveCount(
    0,
  );
  await page.getByTestId("history-subtab-projection").click();
  await expect(
    page
      .getByTestId("hub-history-panel")
      .getByRole("combobox", { name: "执行 Runner" }),
  ).toHaveCount(0);
  await page.getByRole("button", { name: "对话", exact: true }).click();
  const handoff = page.getByRole("region", { name: "跨 Agent 交接" });
  await expect(handoff).toBeVisible();
  const handoffBox = await handoff.boundingBox();
  const finalTabsBox = await tabs.boundingBox();
  expect(handoffBox!.y).toBeLessThan(finalTabsBox!.y);
});

test("停止状态未知时提示原因且确认后恢复按钮可用", async ({ page }) => {
  await mockHub(page, { unknown: true, messages: [], count: 0 });
  await page.goto(server.url);
  await page.getByRole("button", { name: /对话验收会话/ }).click();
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
  await page.getByRole("button", { name: /对话验收会话/ }).click();
  await expect(page.getByText("停止状态未知，不能直接再次启动")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "停止运行" })).toBeVisible();
});

test("运行中不显示会话操作，首屏直接显示对话", async ({ page }) => {
  await mockHub(page, { running: true, count: 1 });
  await page.goto(server.url);
  await page.getByRole("button", { name: /对话验收会话/ }).click();
  await expect(page.locator("details.hub-ops")).toHaveCount(0);
  await expect(page.getByText("来自 Hub 规范历史")).toBeVisible();
});

test("会话页可全屏并用 Escape 退出", async ({ page }) => {
  await mockHub(page, { messages: [], count: 0 });
  await page.goto(server.url);
  await page.getByRole("button", { name: /对话验收会话/ }).click();
  const normalContent = await page.locator(".hub-content").boundingBox();
  const normalConversation = await page
    .locator(".hub-conversation")
    .boundingBox();
  expect(normalConversation!.width).toBeGreaterThan(normalContent!.width * 0.9);
  await page.getByTestId("hub-fullscreen-toggle").click();
  await expect(page.locator(".hub-content")).toHaveClass(/fullscreen/);
  await expect(page.getByTestId("hub-fullscreen-toggle")).toHaveText(
    /退出全屏/,
  );
  const fullscreenWidth = await page.evaluate(() => innerWidth);
  const contentBox = await page.locator(".hub-content").boundingBox();
  const conversationBox = await page.locator(".hub-conversation").boundingBox();
  expect(contentBox!.width).toBeGreaterThan(fullscreenWidth * 0.9);
  expect(conversationBox!.width).toBeGreaterThan(fullscreenWidth * 0.8);
  await page.keyboard.press("Escape");
  await expect(page.locator(".hub-content")).not.toHaveClass(/fullscreen/);
  await expect(page.getByTestId("hub-fullscreen-toggle")).toHaveText(/全屏/);
});

test("390px 下对话与页签不产生横向溢出", async ({ page }) => {
  await mockHub(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(server.url);
  await page.getByRole("button", { name: /对话验收会话/ }).click();
  await expect(
    page.getByRole("button", { name: "对话", exact: true }),
  ).toBeVisible();
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth > window.innerWidth,
  );
  expect(overflow).toBe(false);
});
