import { test, expect } from "@playwright/test";
import { mkdirSync, writeFileSync } from "node:fs";
import path from "node:path";
import {
  buildServerBinary,
  createWorkspace,
  removeWorkspace,
  startServer,
  stopServer,
  waitForLaunchesToFinish,
  type ServerHandle,
  type Workspace,
} from "./helpers";

// The 对话 tab is a second view of the terminal's own session: it reads the
// native transcript stream, pairs each tool call with its result by callId and
// writes prompts back into the same PTY. These cases pin that contract end to
// end — no second Agent process, no protocol bridge, and the terminal keeps its
// socket while the chat tab is open.
const nativeID = "eeeeeeee-2222-4222-8222-eeeeeeeeeeee";

const fakeAgent = `
const out = (line) => process.stdout.write(line + "\\r\\n");
out("CHAT-AGENT-READY");
if (!process.argv.includes("--resume") && process.env.CLAUDE_CONFIG_DIR) {
  const fs = require("node:fs"), path = require("node:path");
  const folder = path.join(process.env.CLAUDE_CONFIG_DIR, "projects", "new-chat-fixture");
  fs.mkdirSync(folder, { recursive: true });
  fs.writeFileSync(path.join(folder, "ffffffff-3333-4333-8333-ffffffffffff.jsonl"), JSON.stringify({
    type: "user", sessionId: "ffffffff-3333-4333-8333-ffffffffffff", cwd: process.cwd(),
    message: { role: "user", content: "新建会话已写入原生记录" },
  }) + "\\n");
}
require("node:readline").createInterface({ input: process.stdin })
  .on("line", (s) => {
    const clean = s.replace(/\\u001b\\[[0-9;]*[A-Za-z]/g, "").trim();
    if (clean === "quit") process.exit(0);
    out("ECHO:" + clean);
  });
setTimeout(() => process.exit(0), 30000);
`;

let server: ServerHandle | undefined;
let workspace: Workspace;
let cwd = "";
let url = "";

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-chat-");
  cwd = path.join(workspace.root, "对话工作区");
  mkdirSync(cwd, { recursive: true });

  // A Claude transcript with the shapes Chat View renders: a prompt, a tool
  // call plus its result patch, a task list and a closing answer.
  const records: Array<Record<string, unknown>> = [
    {
      type: "user",
      sessionId: nativeID,
      cwd,
      timestamp: "2026-10-31T10:00:00Z",
      message: { role: "user", content: "把按钮改成圆角，然后跑一次测试" },
    },
    {
      type: "assistant",
      sessionId: nativeID,
      cwd,
      timestamp: "2026-10-31T10:00:05Z",
      message: {
        role: "assistant",
        content: [
          {
            type: "tool_use",
            id: "toolu_edit",
            name: "Edit",
            input: {
              file_path: "web/src/button.css",
              old_string: "border-radius: 0;",
              new_string: "border-radius: 6px;",
            },
          },
        ],
      },
    },
    {
      type: "user",
      sessionId: nativeID,
      cwd,
      timestamp: "2026-10-31T10:00:07Z",
      message: {
        role: "user",
        content: [
          {
            type: "tool_result",
            tool_use_id: "toolu_edit",
            content: "The file web/src/button.css has been updated.",
          },
        ],
      },
      toolUseResult: {
        filePath: "web/src/button.css",
        structuredPatch: [{ lines: ["-border-radius: 0;", "+border-radius: 6px;"] }],
      },
    },
    {
      type: "assistant",
      sessionId: nativeID,
      cwd,
      timestamp: "2026-10-31T10:00:09Z",
      message: {
        role: "assistant",
        content: [
          {
            type: "tool_use",
            id: "toolu_todo",
            name: "TodoWrite",
            input: {
              todos: [
                { content: "改样式", status: "completed" },
                { content: "跑测试", status: "in_progress" },
              ],
            },
          },
        ],
      },
    },
    {
      type: "assistant",
      sessionId: nativeID,
      cwd,
      timestamp: "2026-10-31T10:00:20Z",
      message: {
        role: "assistant",
        stop_reason: "end_turn",
        content: [{ type: "text", text: "样式改好了，测试正在跑。" }],
      },
    },
  ];
  const claudeDir = path.join(workspace.claudeHome, "projects", "D--chat-workspace");
  mkdirSync(claudeDir, { recursive: true });
  writeFileSync(
    path.join(claudeDir, `${nativeID}.jsonl`),
    records.map((record) => JSON.stringify(record)).join("\n") + "\n",
  );

  const fake = path.join(workspace.root, "chat-agent.cjs");
  writeFileSync(fake, fakeAgent);
  server = await startServer({
    workspace,
    args: ["--codex-bin", fake, "--claude-bin", fake],
  });
  url = server.url;
});

test.afterAll(async () => {
  if (server) await waitForLaunchesToFinish(server.url);
  await stopServer(server);
  removeWorkspace(workspace);
});

test("对话视图渲染消息、工具卡片与任务清单，终端保持连接", async ({ page }) => {
  await page.goto(url);
  await page.getByTestId("session-card").first().locator(".session-select").click();

  // The terminal stays the default tab; 对话 is an explicit second view.
  await expect(page.getByTestId("panel-tab-terminal")).toHaveAttribute("aria-selected", "true");
  await page.getByTestId("panel-tab-chat").click();
  await expect(page.getByTestId("panel-tab-chat")).toHaveAttribute("aria-selected", "true");
  await expect(page.getByTestId("chat-view")).toBeVisible();

  // Messages come from the transcript stream, not from the terminal screen.
  await expect(page.getByTestId("chat-message").first()).toContainText("把按钮改成圆角");

  // A tool call and its result become one card inside the execution details.
  await page.getByTestId("chat-execution-group").locator("summary").first().click();
  const tool = page.getByTestId("chat-tool").first();
  await expect(tool).toContainText("Edit");
  await tool.locator(".chat-card-head").click();
  await expect(tool).toContainText("web/src/button.css");
  await expect(tool.locator(".chat-diff-count")).toHaveText("+1 -1");
  await expect(tool.locator(".chat-diff-body")).toContainText("+border-radius: 6px;");

  // The task list renders as its own card.
  await expect(page.getByTestId("chat-plan")).toContainText("跑测试");
  await expect(page.getByTestId("chat-plan")).toContainText("进行中");

  // Without a managed launch the composer is read-only and points at the terminal.
  await expect(page.getByTestId("chat-composer-readonly")).toBeVisible();
  await expect(page.getByTestId("chat-composer")).toHaveCount(0);
});

test("对话输入写回同一 PTY，切到对话不打断终端", async ({ page }) => {
  await page.goto(url);
  await page.getByTestId("session-card").first().locator(".session-select").click();
  await page.getByTestId("panel-open-session").click();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接", { timeout: 20000 });
  await expect(page.locator(".xterm-rows")).toContainText("CHAT-AGENT-READY", { timeout: 20000 });

  // Switching views must not drop the socket or the replay buffer.
  await page.getByTestId("panel-tab-chat").click();
  await expect(page.getByTestId("chat-composer")).toBeVisible({ timeout: 20000 });
  await page.getByTestId("panel-tab-terminal").click();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接");
  await expect(page.locator(".xterm-rows")).toContainText("CHAT-AGENT-READY");

  // Chat shares the terminal's single input lock: read-only blocks it.
  await page.getByTestId("panel-tab-chat").click();
  await expect(page.getByTestId("chat-lock-status")).toContainText("只读");
  await expect(page.getByTestId("chat-send")).toBeDisabled();
  await page.getByTestId("chat-input-toggle").click();
  await expect(page.getByTestId("chat-lock-status")).toContainText("网页输入已开启");

  // A GUI prompt enters the same PTY as the terminal.
  // Simulate a lost/ambiguous delivery result: the retry must reuse its id.
  const receipts: string[] = [];
  await page.route("**/api/launches/*/input", async (route) => {
    const body = route.request().postDataJSON() as { id: string };
    receipts.push(body.id);
    if (receipts.length === 1) {
      await route.fulfill({ status: 409, json: { error: "input outcome unknown" } });
    } else {
      await route.continue();
    }
  });
  await page.getByTestId("chat-input").fill("hello from chat");
  // Confirming an IME composition with Enter must not submit a prompt.
  await page.getByTestId("chat-input").dispatchEvent("keydown", { key: "Enter", isComposing: true });
  expect(receipts).toHaveLength(0);
  await page.getByTestId("chat-send").click();
  await expect(page.getByTestId("chat-error")).toContainText("input outcome unknown");
  await expect(page.getByTestId("chat-input")).toHaveValue("hello from chat");
  await page.getByTestId("chat-send").click();
  await expect(page.getByTestId("chat-input")).toHaveValue("");
  expect(receipts).toHaveLength(2);
  expect(receipts[1]).toBe(receipts[0]);
  await page.getByTestId("panel-tab-terminal").click();
  await expect(page.locator(".xterm-rows")).toContainText("ECHO:hello from chat", { timeout: 20000 });
});

test("释放输入锁后对话立即回到只读，同一把锁不能被两个视图分别持有", async ({ page }) => {
  await page.goto(url);
  await page.getByTestId("session-card").first().locator(".session-select").click();
  await page.getByTestId("panel-open-session").click();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接", { timeout: 20000 });

  // Enabling from the terminal is visible to the chat composer.
  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("terminal-status")).toContainText("网页输入已开启");
  await page.getByTestId("panel-tab-chat").click();
  await expect(page.getByTestId("chat-lock-status")).toContainText("网页输入已开启");
  await expect(page.getByTestId("chat-input")).toBeEnabled();

  // Releasing from the chat composer releases the terminal's lock too.
  await page.getByTestId("chat-input-toggle").click();
  await expect(page.getByTestId("chat-lock-status")).toContainText("只读");
  await expect(page.getByTestId("chat-input")).toBeDisabled();
  await page.getByTestId("panel-tab-terminal").click();
  await expect(page.getByTestId("terminal-status")).toContainText("只读");
});

test("390px 窄屏的对话视图没有横向溢出", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(url);
  // Below the layout breakpoint the session list lives in the drawer.
  await page.getByTestId("sidebar-toggle").click();
  await page.getByTestId("session-card").first().locator(".session-select").click();
  await page.getByTestId("panel-tab-chat").click();
  await expect(page.getByTestId("chat-view")).toBeVisible();
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - window.innerWidth,
  );
  expect(overflow).toBeLessThanOrEqual(0);
});

test("新建会话自动绑定，旧会话不会取得新 PTY 的输入权", async ({ page, request }) => {
  const freshCwd = path.join(workspace.root, "新建绑定工作区");
  mkdirSync(freshCwd, { recursive: true });
  await page.goto(url);
  await page.getByTestId("new-session-open").click();
  await page.getByTestId("new-session-agent").selectOption("claude");
  await page.getByTestId("new-session-cwd").fill(freshCwd);
  await page.getByTestId("new-session-submit").click();
  await expect(page.getByTestId("new-session-terminal")).toBeVisible();
  await page.getByTestId("new-session-terminal").click();
  await expect(page.getByTestId("panel-tab-chat")).toBeVisible({ timeout: 15000 });
  await page.getByTestId("panel-tab-chat").click();
  await expect(page.getByTestId("chat-message")).toContainText("新建会话已写入原生记录");
  await expect(page.getByTestId("chat-composer")).toBeVisible();
  const status = await (await request.get(url + "/api/status")).json();
  const launch = status.launches.find((item: { cwd: string }) => item.cwd === freshCwd);
  expect(launch.nativeSessionId).toBe("ffffffff-3333-4333-8333-ffffffffffff");
  expect(launch.activity).toBe("idle");
  const rejected = await request.post(url + `/api/launches/${launch.id}/input`, {
    data: { id: "wrong-session", kind: "prompt", text: "do not send", sessionKey: "claude:old" },
  });
  expect(rejected.status()).toBe(409);
  // Chat now shares the terminal lock; acquire it before sending.
  await page.getByTestId("chat-input-toggle").click();
  await expect(page.getByTestId("chat-lock-status")).toContainText("网页输入已开启");
  await page.getByTestId("chat-input").fill("new-bound-prompt");
  await page.getByTestId("chat-send").click();
  await expect(page.getByTestId("chat-input")).toHaveValue("");
  await page.getByTestId("panel-tab-terminal").click();
  await expect(page.locator(".xterm-rows")).toContainText("ECHO:new-bound-prompt");
});

test("重连 backlog 替换窗口，append 保留历史提示，reset 清理旧消息并检查登录", async ({ page }) => {
  await page.addInitScript(() => {
    const Native = window.EventSource;
    class Source extends EventTarget {
      onopen: (() => void) | null = null;
      onerror: (() => void) | null = null;
      closed = false;
      constructor(address: string | URL) {
        super();
        if (!String(address).includes("/sessions/")) return new Native(address) as unknown as Source;
        (window as unknown as { chatSource: Source }).chatSource = this;
        setTimeout(() => this.onopen?.(), 0);
      }
      close() { this.closed = true; }
    }
    window.EventSource = Source as unknown as typeof EventSource;
  });
  await page.goto(url);
  await page.getByTestId("session-card").first().locator(".session-select").click();
  await page.getByTestId("panel-tab-chat").click();
  const emit = async (event: string, texts: string[], extra: Record<string, unknown> = {}) => {
    await page.evaluate(({ event, texts, extra }) => {
      (window as unknown as { chatSource: EventTarget }).chatSource.dispatchEvent(new MessageEvent(event, { data: JSON.stringify({
        messages: texts.map((text) => ({ role: "assistant", text })), nextOffset: 100, ...extra,
      }) }));
    }, { event, texts, extra });
  };
  await emit("backlog", ["first"], { hasOlder: true });
  await emit("append", ["second"]);
  await expect(page.getByTestId("chat-message")).toHaveCount(2);
  await expect(page.locator(".chat-hint")).toBeVisible();
  await emit("backlog", ["first", "second"], { hasOlder: true });
  await expect(page.getByTestId("chat-message")).toHaveCount(2);
  await emit("reset", ["rewound"], { hasOlder: false, reason: "rewind reset" });
  await expect(page.getByTestId("chat-message")).toHaveCount(1);
  await expect(page.getByTestId("chat-message")).toContainText("rewound");
  await expect(page.locator(".chat-hint")).toHaveCount(0);
  let probes = 0;
  await page.route("**/api/auth/status", async (route) => {
    probes++;
    await route.fulfill({ json: { mode: "hub", authenticated: false, admin: false, allowedRepos: [] } });
  });
  await page.evaluate(() => (window as unknown as { chatSource: { onerror: () => void } }).chatSource.onerror());
  await expect.poll(() => probes).toBeGreaterThan(0);
  await expect.poll(() => page.evaluate(() => (window as unknown as { chatSource: { closed: boolean } }).chatSource.closed)).toBe(true);
});

test("真实 Local 装配报告审批活动态并拒绝对话写入", async ({ request }) => {
  const id = "abababab-4444-4444-8444-abababababab";
  const approvalCwd = path.join(workspace.root, "审批活动态工作区");
  const folder = path.join(workspace.codexHome, "sessions", "2026", "11", "09");
  mkdirSync(approvalCwd, { recursive: true });
  mkdirSync(folder, { recursive: true });
  writeFileSync(path.join(folder, "rollout-approval.jsonl"), [
    { type: "session_meta", payload: { id, cwd: approvalCwd } },
    { type: "event_msg", payload: { type: "exec_approval_request", command: "needs permission" } },
  ].map((record) => JSON.stringify(record)).join("\n") + "\n");
  await request.post(url + "/api/refresh", { data: {} });
  const catalog = await (await request.get(url + `/api/sessions?q=${id}`)).json();
  const session = catalog.sessions.find((item: { id: string }) => item.id === id);
  expect(session).toBeTruthy();
  const opened = await request.post(url + `/api/sessions/${encodeURIComponent(session.key)}/open`, { data: {} });
  expect(opened.ok()).toBeTruthy();
  const launch = await opened.json();
  await expect.poll(async () => {
    const result = await (await request.get(url + "/api/status")).json();
    return result.launches.find((item: { id: string }) => item.id === launch.id)?.status;
  }).toBe("running");
  const result = await (await request.get(url + "/api/status")).json();
  expect(result.launches.find((item: { id: string }) => item.id === launch.id).activity).toBe("awaiting_approval");
  const rejected = await request.post(url + `/api/launches/${launch.id}/input`, {
    data: { id: "production-approval", kind: "prompt", text: "do not type", sessionKey: session.key },
  });
  expect(rejected.status()).toBe(409);
});
