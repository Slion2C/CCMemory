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
  await page.getByTestId("session-card").locator(".session-select").click();

  // The terminal stays the default tab; 对话 is an explicit second view.
  await expect(page.getByTestId("panel-tab-terminal")).toHaveAttribute("aria-selected", "true");
  await page.getByTestId("panel-tab-chat").click();
  await expect(page.getByTestId("panel-tab-chat")).toHaveAttribute("aria-selected", "true");
  await expect(page.getByTestId("chat-view")).toBeVisible();

  // Messages come from the transcript stream, not from the terminal screen.
  await expect(page.getByTestId("chat-message").first()).toContainText("把按钮改成圆角");

  // A tool call and its result are one card, with the record-level patch.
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
  await page.getByTestId("session-card").locator(".session-select").click();
  await page.getByTestId("panel-open-session").click();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接", { timeout: 20000 });
  await expect(page.locator(".xterm-rows")).toContainText("CHAT-AGENT-READY", { timeout: 20000 });

  // Switching views must not drop the socket or the replay buffer.
  await page.getByTestId("panel-tab-chat").click();
  await expect(page.getByTestId("chat-composer")).toBeVisible({ timeout: 20000 });
  await page.getByTestId("panel-tab-terminal").click();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接");
  await expect(page.locator(".xterm-rows")).toContainText("CHAT-AGENT-READY");

  // A GUI prompt enters the same PTY as the terminal.
  await page.getByTestId("panel-tab-chat").click();
  await page.getByTestId("chat-input").fill("hello from chat");
  await page.getByTestId("chat-send").click();
  await expect(page.getByTestId("chat-input")).toHaveValue("");
  await page.getByTestId("panel-tab-terminal").click();
  await expect(page.locator(".xterm-rows")).toContainText("ECHO:hello from chat", { timeout: 20000 });
});

test("390px 窄屏的对话视图没有横向溢出", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(url);
  // Below the layout breakpoint the session list lives in the drawer.
  await page.getByTestId("sidebar-toggle").click();
  await page.getByTestId("session-card").locator(".session-select").click();
  await page.getByTestId("panel-tab-chat").click();
  await expect(page.getByTestId("chat-view")).toBeVisible();
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - window.innerWidth,
  );
  expect(overflow).toBeLessThanOrEqual(0);
});
