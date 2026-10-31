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
  writeCodexTranscript,
  type ServerHandle,
  type Workspace,
} from "./helpers";

// The right-hand panel is the terminal surface (no modal overlay, no native
// window). These cases pin the panel contract end to end: a card click opens the
// inline panel without starting anything, 「在网页终端中继续」 starts a hidden
// worker that the same panel can be typed into, the 历史 tab still pages, and
// closing the panel leaves the launch running. A brand-new session opens in the
// same panel.
const nativeID = "dddddddd-1111-4111-8111-dddddddddddd";
const fakeAgent = `
const out = (line) => process.stdout.write(line + "\\r\\n");
out("PANEL-AGENT-READY");
require("node:readline").createInterface({ input: process.stdin })
  .on("line", (s) => {
    if (s.trim() === "quit") process.exit(0);
    out("ECHO:" + s.trim());
  });
setTimeout(() => process.exit(0), 25000);
`;

let server: ServerHandle | undefined;
let workspace: Workspace;
let cwd = "";
let terminalCWD = "";
let url = "";

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-panel-");
  cwd = path.join(workspace.root, "面板工作区");
  terminalCWD = path.join(workspace.root, "面板新建工作区");
  for (const dir of [cwd, terminalCWD]) mkdirSync(dir, { recursive: true });

  const sessionDir = path.join(workspace.codexHome, "sessions", "2026", "10", "31");
  const records: Array<Record<string, unknown>> = [
    { type: "session_meta", payload: { id: nativeID, cwd } },
    {
      type: "response_item",
      timestamp: "2026-10-31T10:00:00Z",
      payload: {
        type: "message",
        role: "user",
        content: [{ type: "input_text", text: "面板测试会话的首条消息" }],
      },
    },
  ];
  // Cross the 2 MiB history window so the 历史 tab still proves paging.
  for (let i = 0; i < 60; i++) {
    records.push({
      type: "response_item",
      timestamp: "2026-10-31T10:02:00Z",
      payload: {
        type: "message",
        role: i % 2 === 0 ? "assistant" : "user",
        content: [
          {
            type: i % 2 === 0 ? "output_text" : "input_text",
            text: `历史消息第 ${i} 条`,
          },
        ],
      },
    });
    records.push({
      type: "turn_context",
      timestamp: "2026-10-31T10:02:01Z",
      payload: { padding: "x".repeat(40000) },
    });
  }
  writeCodexTranscript(
    path.join(sessionDir, "rollout-panel.jsonl"),
    records,
  );
  writeFileSync(
    path.join(workspace.codexHome, "session_index.jsonl"),
    JSON.stringify({ id: nativeID, thread_name: "面板测试会话" }) + "\n",
  );

  const fake = path.join(workspace.root, "panel-agent.cjs");
  writeFileSync(fake, fakeAgent);
  // --codex-bin / --claude-bin point at a Node echo program: no real Agent,
  // login or model call. No --native-terminal and no --hidden-terminal, so the
  // specs exercise the default hidden launch shape.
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

test("点击会话在右侧面板打开终端且不启动进程；继续后在面板内回显；关闭不结束终端", async ({
  page,
  request,
}) => {
  await page.goto(url);

  // Nothing is selected: the panel is absent and the list keeps the full width.
  await expect(page.getByTestId("session-panel")).toHaveCount(0);

  const before = (await (await request.get(url + "/api/status")).json()) as {
    launches: Array<{ cwd?: string }>;
  };
  expect(before.launches).toHaveLength(0);

  await page.getByTestId("session-card").locator(".session-select").click();

  // The panel is part of the layout: no backdrop, no dialog, no focus trap.
  const panel = page.getByRole("complementary", { name: "会话面板" });
  await expect(panel).toBeVisible();
  await expect(page.getByTestId("session-panel")).toBeVisible();
  await expect(page.getByTestId("terminal-dialog")).toHaveCount(0);
  await expect(page.locator(".terminal-overlay")).toHaveCount(0);
  await expect(page.locator('[aria-modal="true"]')).toHaveCount(0);
  await expect(page.getByTestId("panel-tab-terminal")).toHaveAttribute(
    "aria-selected",
    "true",
  );
  await expect(page.getByTestId("panel-title")).toHaveText("面板测试会话");
  await expect(page.getByTestId("panel-cwd")).toHaveText(cwd);
  await expect(page.getByTestId("panel-session-id")).toHaveText(nativeID);
  await expect(page.getByTestId("panel-launch-status")).toHaveText(
    "尚未在此会话中启动终端",
  );

  // Opening the panel must not create a launch: no worker, no native window.
  const afterClick = (await (await request.get(url + "/api/status")).json()) as {
    launches: unknown[];
  };
  expect(afterClick.launches).toHaveLength(0);

  // The explicit action starts a hidden worker and the panel shows it inline.
  await page.getByTestId("panel-open-session").click();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接", {
    timeout: 20000,
  });
  const terminal = page.locator(".xterm-rows");
  await expect(terminal).toContainText("PANEL-AGENT-READY", { timeout: 20000 });

  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("terminal-status")).toContainText("网页输入已开启");
  await page.locator(".terminal-host").click();
  await page.keyboard.type("panel-echo\r");
  await expect(terminal).toContainText("ECHO:panel-echo", { timeout: 15000 });

  // Closing the panel unmounts the browser view but never stops the launch.
  await page.getByTestId("panel-close").click();
  await expect(page.getByTestId("session-panel")).toHaveCount(0);
  await expect
    .poll(async () => {
      const body = (await (await request.get(url + "/api/status")).json()) as {
        launches: Array<{ cwd?: string; status?: string }>;
      };
      return body.launches.find((item) => item.cwd === cwd)?.status;
    })
    .toBe("running");

  // Reopening the panel replays the worker's recent output in the same panel.
  await page.getByTestId("session-card").locator(".session-select").click();
  await expect(page.getByTestId("session-panel")).toBeVisible();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接", {
    timeout: 20000,
  });
  await expect(page.locator(".xterm-rows")).toContainText("ECHO:panel-echo", {
    timeout: 20000,
  });
});

test("面板的“历史”标签仍先开最新页并向前分页；Escape 关闭面板", async ({ page }) => {
  await page.goto(url);
  await page.getByTestId("session-card").locator(".session-select").click();
  await expect(page.getByTestId("panel-tab-history")).toHaveAttribute(
    "aria-selected",
    "false",
  );
  await page.getByTestId("panel-tab-history").click();
  await expect(page.getByTestId("panel-tab-history")).toHaveAttribute(
    "aria-selected",
    "true",
  );

  const history = page.getByTestId("history-panel");
  await expect(history).toBeVisible();
  await expect(history.getByText("历史消息第 59 条", { exact: false })).toBeVisible();
  await expect(page.getByTestId("load-older")).toBeVisible();
  await page.getByTestId("load-older").click();
  await expect(
    history.getByText("历史消息第 0 条", { exact: false }),
  ).toBeVisible();

  // Escape collapses the panel when focus is not inside the xterm input.
  await page.getByTestId("panel-tab-history").click();
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("session-panel")).toHaveCount(0);
});

test("新建会话的终端在右侧面板中打开，标题显示工作目录", async ({ page }) => {
  await page.goto(url);
  await page.getByTestId("new-session-open").click();
  await page.getByTestId("new-session-cwd").fill(terminalCWD);
  await page.getByTestId("new-session-submit").click();
  await expect(page.getByTestId("new-session-status")).toHaveText("终端运行中", {
    timeout: 20000,
  });

  await page.getByTestId("new-session-terminal").click();
  const panel = page.getByTestId("session-panel");
  await expect(panel).toBeVisible();
  await expect(panel.getByTestId("panel-terminal")).toBeVisible();
  // A bare launch has no catalog row, so its title is the working directory and
  // there is no history tab.
  await expect(panel.getByTestId("panel-title")).toHaveText(terminalCWD);
  await expect(panel.getByTestId("panel-cwd")).toHaveText(terminalCWD);
  await expect(panel.getByTestId("panel-tab-history")).toHaveCount(0);

  await expect(page.getByTestId("terminal-status")).toContainText("已连接", {
    timeout: 20000,
  });
  await expect(page.locator(".xterm-rows")).toContainText("PANEL-AGENT-READY", {
    timeout: 20000,
  });

  await page.getByTestId("input-toggle").click();
  await page.locator(".terminal-host").click();
  await page.keyboard.type("web-new-panel\r");
  await expect(page.locator(".xterm-rows")).toContainText("ECHO:web-new-panel", {
    timeout: 15000,
  });

  // Closing the dialog's panel leaves the new launch running.
  await page.getByTestId("panel-close").click();
  await expect(page.getByTestId("session-panel")).toHaveCount(0);
});
