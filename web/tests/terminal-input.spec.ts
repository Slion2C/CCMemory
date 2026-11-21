import { test, expect, type Page } from "@playwright/test";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import {
  buildServerBinary,
  createWorkspace,
  removeWorkspace,
  spawnWorker,
  startServer,
  stopServer,
  stopWorker,
  waitForWorkerReady,
  writeCodexTranscript,
  writeLaunchSpec,
  type ServerHandle,
  type WorkerHandle,
  type Workspace,
} from "./helpers";

const nativeID = "12345678-1234-4234-8234-123456789abc";
const launchID = "cccccccccccccccccccccccccccccccc";
const delay = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

// A fake Agent that behaves like a long-running CLI: it echoes lines, reports
// its console size on demand, and turns Ctrl+C into a visible interruption.
// The size query shells out to a small Go helper because Node/libuv reports the
// stale ConPTY screen-buffer size, while the helper reads the console window
// size (the same value `stty size` / term.GetSize exposes).
const FAKE_AGENT = `
const { execFileSync } = require("node:child_process");
const out = (line) => process.stdout.write(line + "\\r\\n");
let sleepTimer = null;
const interrupt = () => {
  if (sleepTimer) {
    clearInterval(sleepTimer);
    sleepTimer = null;
    out("CTRL-C-INTERRUPTED");
  } else {
    out("CTRL-C-IDLE");
  }
};
process.on("SIGINT", interrupt);
// Like a TUI, consume Ctrl+C as a key instead of depending on inherited
// Windows console Ctrl+C-ignore state or a cooked read surviving interruption.
if (process.stdin.isTTY) process.stdin.setRawMode(true);
let buffer = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => {
  for (const key of chunk) {
    if (key === "\u0003") { buffer = ""; interrupt(); continue; }
    if (key !== "\\r" && key !== "\\n") { buffer += key; continue; }
    const line = buffer;
    buffer = "";
    if (line === "quit") {
      process.exit(0);
    } else if (line === "sleep") {
      out("SLEEPING");
      sleepTimer = setInterval(() => {}, 500);
    } else if (line === "size") {
      execFileSync(process.argv[2], [], { stdio: "inherit" });
    } else {
      out("ECHO:" + line);
    }
  }
});
process.stdin.on("end", () => {});
out("FAKE-READY");
`;

// Windows console window size, printed to the inherited console so the PTY (and
// therefore the browser) observes the real post-resize dimensions.
const SIZE_HELPER = `//go:build windows

package main

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

type screenBufferInfo struct {
	SizeX, SizeY                                     int16
	CursorX, CursorY                                 int16
	Attributes                                       uint16
	WindowLeft, WindowTop, WindowRight, WindowBottom int16
	MaximumWindowX, MaximumWindowY                   int16
}

var (
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleScreenBufferInfo = kernel32.NewProc("GetConsoleScreenBufferInfo")
)

func main() {
	var info screenBufferInfo
	result, _, err := procGetConsoleScreenBufferInfo.Call(
		uintptr(syscall.Handle(os.Stdout.Fd())),
		uintptr(unsafe.Pointer(&info)),
	)
	if result == 0 {
		fmt.Printf("SIZE-ERROR:%v\\r\\n", err)
		return
	}
	fmt.Printf("SIZE:%d %d\\r\\n",
		int(info.WindowRight-info.WindowLeft+1),
		int(info.WindowBottom-info.WindowTop+1))
}
`;

let server: ServerHandle | undefined;
let worker: WorkerHandle | undefined;
let workspace: Workspace | undefined;
let url = "";
let launchSpec = "";
let helperDir = "";
let helperBinary = "";

const readNativeLog = () => worker?.readLog() ?? "";

async function openTerminal(page: Page) {
  await page.goto(url);
  await page.getByTestId("session-options").click();
  await expect(page.getByTestId("open-terminal")).toBeVisible();
  await page.getByTestId("open-terminal").click();
  await expect(page.getByTestId("session-panel")).toBeVisible();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接");
}

test.beforeAll(() => {
  buildServerBinary();

  helperDir = mkdtempSync(path.join(os.tmpdir(), "agentrepo-size-helper-"));
  const source = path.join(helperDir, "main.go");
  writeFileSync(source, SIZE_HELPER);
  helperBinary = path.join(helperDir, "size-helper.exe");
  execFileSync("go", ["build", "-o", helperBinary, source], {
    cwd: path.resolve(".."),
    stdio: "inherit",
  });
});

test.afterAll(() => {
  if (helperDir) rmSync(helperDir, { recursive: true, force: true });
});

test.beforeEach(async () => {
  workspace = createWorkspace("agentrepo-input-");
  const cwd = path.join(workspace.root, "输入工作区");
  mkdirSync(cwd, { recursive: true });
  const sessionDir = path.join(workspace.codexHome, "sessions", "2026", "10", "31");
  writeCodexTranscript(path.join(sessionDir, "rollout-input.jsonl"), [
    { type: "session_meta", payload: { id: nativeID, cwd } },
    {
      type: "response_item",
      timestamp: "2026-10-31T10:00:00Z",
      payload: {
        type: "message",
        role: "user",
        content: [{ type: "input_text", text: "网页输入测试会话" }],
      },
    },
  ]);
  writeFileSync(
    path.join(workspace.codexHome, "session_index.jsonl"),
    JSON.stringify({ id: nativeID, thread_name: "网页输入测试会话" }) + "\n",
  );

  const fakeAgent = path.join(workspace.root, "fake-agent.cjs");
  writeFileSync(fakeAgent, FAKE_AGENT);

  // Same key derivation as the catalog, so LaunchStatus discovers this launch
  // from /api/status instead of starting a second terminal.
  const key = createHash("sha256")
    .update("codex:" + nativeID)
    .digest("hex")
    .slice(0, 32);
  launchSpec = path.join(workspace.data, "launches", launchID + ".json");
  writeLaunchSpec(launchSpec, {
    id: launchID,
    key,
    agent: "codex",
    sessionId: nativeID,
    cwd,
    home: workspace.codexHome,
    executable: process.execPath,
    args: [fakeAgent, helperBinary],
    writable: false,
    created: new Date().toISOString(),
  });

  worker = spawnWorker(launchSpec, path.join(workspace.root, "native.log"));
  server = await startServer({ workspace });
  url = server.url;
  await waitForWorkerReady(launchSpec, readNativeLog);
});

test.afterEach(async () => {
  await stopWorker(worker);
  await stopServer(server);
  removeWorkspace(workspace);
  worker = undefined;
  server = undefined;
  workspace = undefined;
  url = "";
  launchSpec = "";
});

test("默认只读；显式开启后键盘与粘贴进入 PTY，切回只读立即停止", async ({
  page,
}) => {
  await openTerminal(page);
  const terminal = page.locator(".xterm-rows");
  await expect(page.getByTestId("terminal-status")).toContainText(
    "已连接 · 只读",
  );
  await expect(page.getByTestId("terminal-status")).toContainText("只读");
  await expect(page.getByTestId("send-ctrl-c")).toBeDisabled();

  await page.locator(".terminal-host").click();
  await page.keyboard.type("before-enable\r");
  await page.waitForTimeout(700);
  await expect(terminal).not.toContainText("ECHO:before-enable");
  expect(readNativeLog()).not.toContain("ECHO:before-enable");

  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("input-toggle")).toHaveAttribute(
    "aria-checked",
    "true",
  );
  await expect(page.getByTestId("terminal-status")).toContainText("网页输入已开启");
  await expect(page.getByTestId("terminal-status")).toContainText(
    "网页输入已开启",
  );
  await expect(page.getByTestId("send-ctrl-c")).toBeEnabled();

  await page.locator(".terminal-host").click();
  await page.keyboard.type("hello-browser\r");
  await expect(terminal).toContainText("ECHO:hello-browser");
  await expect.poll(readNativeLog).toContain("ECHO:hello-browser");

  // Paste goes through the same onData byte path.
  const pasted = "粘贴-" + "x".repeat(1200);
  await page.keyboard.insertText(pasted);
  await page.keyboard.press("Enter");
  await expect(terminal).toContainText("ECHO:" + pasted);

  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("terminal-status")).toContainText("只读");
  await page.locator(".terminal-host").click();
  await page.keyboard.type("after-off\r");
  await page.waitForTimeout(700);
  await expect(terminal).not.toContainText("ECHO:after-off");
  expect(readNativeLog()).not.toContain("ECHO:after-off");
});

test("Ctrl+C 按钮发送 0x03 并中断运行中的 Agent", async ({ page }) => {
  await openTerminal(page);
  const terminal = page.locator(".xterm-rows");
  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("terminal-status")).toContainText("网页输入已开启");

  await page.locator(".terminal-host").click();
  await page.keyboard.type("sleep\r");
  await expect(terminal).toContainText("SLEEPING");

  await page.getByTestId("send-ctrl-c").click();
  await expect(terminal).toContainText("CTRL-C-INTERRUPTED");
  await expect.poll(readNativeLog).toContain("CTRL-C-INTERRUPTED");

  // The Agent is still alive and its input still works after the interrupt.
  await page.locator(".terminal-host").click();
  await page.keyboard.type("after-interrupt\r");
  await expect(terminal).toContainText("ECHO:after-interrupt");
});

test("尺寸显式作用于共享 PTY，窗口变化不自动调整", async ({ page }) => {
  await openTerminal(page);

  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("terminal-status")).toContainText("网页输入已开启");
  const sizeLabel = page.getByTestId("resize-terminal");
  await expect(sizeLabel).toBeVisible();

  let cols = Number(await sizeLabel.getAttribute("data-cols"));
  let rows = Number(await sizeLabel.getAttribute("data-rows"));
  expect(cols).toBeGreaterThan(0);
  expect(rows).toBeGreaterThan(0);

  await page.locator(".terminal-host").click();
  await page.keyboard.type("size\r");
  const terminal = page.locator(".xterm-rows");
  await expect(terminal).toContainText(`SIZE:${cols} ${rows}`);

  // A browser viewport change alone does not touch the shared PTY.
  await page.setViewportSize({ width: 980, height: 720 });
  await page.waitForTimeout(500);
  await expect(sizeLabel).toHaveAttribute("data-cols", String(cols));

  // Only the explicit action applies the fitted web size to the PTY.
  await page.getByTestId("resize-terminal").click();
  await expect
    .poll(async () => Number(await sizeLabel.getAttribute("data-cols")))
    .not.toBe(cols);
  cols = Number(await sizeLabel.getAttribute("data-cols"));
  rows = Number(await sizeLabel.getAttribute("data-rows"));
  await page.locator(".terminal-host").click();
  await page.keyboard.type("size\r");
  await expect(terminal).toContainText(`SIZE:${cols} ${rows}`);
});

test("两个可写窗口串行输入，并显示“另一个窗口正在输入”", async ({
  page,
  context,
}) => {
  await openTerminal(page);
  const second = await context.newPage();
  await openTerminal(second);

  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("terminal-status")).toContainText("网页输入已开启");
  await expect(second.getByTestId("terminal-status")).toContainText(
    "另一个窗口正在输入",
  );
  await expect(second.getByTestId("terminal-status")).toHaveAttribute("title", /另一个窗口正在输入/);

  // The second window is writable at the mode level but not the writer, so its
  // keystrokes never reach the shared PTY.
  await second.locator(".terminal-host").click();
  await second.keyboard.type("from-second\r");
  await second.waitForTimeout(700);
  await expect(second.locator(".xterm-rows")).not.toContainText(
    "ECHO:from-second",
  );
  await expect(page.locator(".xterm-rows")).not.toContainText(
    "ECHO:from-second",
  );

  await page.locator(".terminal-host").click();
  await page.keyboard.type("from-first\r");
  await expect(page.locator(".xterm-rows")).toContainText("ECHO:from-first");
  await expect(second.locator(".xterm-rows")).toContainText("ECHO:from-first");

  // Closing the writer's browser connection hands the lease to the remaining
  // window, which can then type.
  await page.getByTestId("panel-close").click();
  await expect(second.getByTestId("terminal-status")).toContainText("网页输入已开启");
  await second.locator(".terminal-host").click();
  await second.keyboard.type("from-second\r");
  await expect(second.locator(".xterm-rows")).toContainText("ECHO:from-second");
  await second.close();
});

test("网页连接只读取 PTY 尺寸，不静默调整；只有“调整尺寸”才改变它", async ({
  page,
}) => {
  // Record the shared PTY size from the native side before any browser
  // attaches. A connect-time size frame used to resize the native console
  // silently, which the user never asked for.
  const sizeLines = () =>
    [...readNativeLog().matchAll(/SIZE:(\d+) (\d+)/g)].map(
      (match) => `${match[1]} ${match[2]}`,
    );
  worker!.process.stdin!.write("size\r");
  await expect.poll(() => sizeLines().length).toBeGreaterThan(0);
  const before = sizeLines().at(-1)!;

  await openTerminal(page);
  const sizeLabel = page.getByTestId("resize-terminal");
  await expect(sizeLabel).toBeVisible();
  const [beforeCols, beforeRows] = before.split(" ");

  // The view mirrors the PTY's current size instead of pushing the browser's
  // fitted size into it.
  await expect(sizeLabel).toHaveAttribute("data-cols", beforeCols);
  await expect(sizeLabel).toHaveAttribute("data-rows", beforeRows);

  const connectedChecks = sizeLines().length;
  worker!.process.stdin!.write("size\r");
  await expect.poll(() => sizeLines().length).toBeGreaterThan(connectedChecks);
  expect(sizeLines().at(-1)).toBe(before);

  // Only the explicit action applies the fitted browser size to the PTY.
  await page.getByTestId("resize-terminal").click();
  await expect
    .poll(async () => Number(await sizeLabel.getAttribute("data-cols")))
    .not.toBe(Number(beforeCols));
  const applied = `${await sizeLabel.getAttribute("data-cols")} ${await sizeLabel.getAttribute("data-rows")}`;
  const afterClick = sizeLines().length;
  worker!.process.stdin!.write("size\r");
  await expect.poll(() => sizeLines().length).toBeGreaterThan(afterClick);
  expect(sizeLines().at(-1)).toBe(applied);
});

test("断连后输入锁与可写状态同步清零，不再接受输入", async ({ page }) => {
  await openTerminal(page);
  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("terminal-status")).toContainText(
    "网页输入已开启",
  );
  await expect(page.getByTestId("send-ctrl-c")).toBeEnabled();

  // Killing the worker closes the browser WebSocket. The close handler must
  // clear writable/writer synchronously instead of leaving a stale lock bit.
  await stopWorker(worker);
  worker = undefined;
  await expect(page.getByTestId("terminal-status")).toContainText(
    "连接已断开",
  );
  await expect(page.getByTestId("input-toggle")).toHaveAttribute(
    "aria-checked",
    "false",
  );
  await expect(page.getByTestId("input-toggle")).toBeDisabled();
  await expect(page.getByTestId("send-ctrl-c")).toBeDisabled();
  await expect(page.getByTestId("resize-terminal")).toBeDisabled();

  // A keystroke after the close must not reopen input or reach the PTY.
  await page.locator(".terminal-host").click();
  await page.keyboard.type("after-close\r");
  await page.waitForTimeout(400);
  await expect(page.getByTestId("terminal-status")).toContainText(
    "连接已断开",
  );
  await expect(page.locator(".xterm-rows")).not.toContainText(
    "ECHO:after-close",
  );
});

test("Local 切到历史再切回终端会标记隐藏态并保持 PTY 内容", async ({
  page,
}) => {
  await openTerminal(page);
  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("terminal-status")).toContainText(
    "网页输入已开启",
  );
  await page.locator(".terminal-host").click();
  await page.keyboard.type("tab-return\r");
  await expect(page.locator(".xterm-rows")).toContainText("ECHO:tab-return");

  // The panel keeps the PTY mounted on other tabs; the live view must be told it
  // is hidden (no focus stealing) and refresh when it becomes visible again.
  await page.getByTestId("panel-tab-history").click();
  await expect(page.getByTestId("live-terminal")).toHaveAttribute(
    "data-hidden",
    "true",
  );
  await expect(page.getByTestId("terminal-host")).toBeHidden();

  await page.getByTestId("panel-tab-terminal").click();
  await expect(page.getByTestId("live-terminal")).toHaveAttribute(
    "data-hidden",
    "false",
  );
  await expect(page.getByTestId("terminal-host")).toBeVisible();
  await expect(page.locator(".xterm-rows")).toContainText("ECHO:tab-return");
  await expect(page.getByTestId("terminal-status")).toContainText(
    "网页输入已开启",
  );
});
