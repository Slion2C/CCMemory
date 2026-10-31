import { test, expect, type Page } from "@playwright/test";
import {
  execFileSync,
  spawn,
  spawnSync,
  type ChildProcess,
} from "node:child_process";
import { createHash } from "node:crypto";
import {
  createWriteStream,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import os from "node:os";
import path from "node:path";

const base = path.resolve("..");
const binary = path.join(
  base,
  "work",
  process.platform === "win32" ? "agentrepo-e2e.exe" : "agentrepo-e2e",
);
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
out("FAKE-READY");
let sleepTimer = null;
process.on("SIGINT", () => {
  if (sleepTimer) {
    clearInterval(sleepTimer);
    sleepTimer = null;
    out("CTRL-C-INTERRUPTED");
  } else {
    out("CTRL-C-IDLE");
  }
});
let buffer = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => {
  buffer += chunk;
  let index;
  while ((index = buffer.indexOf("\\n")) >= 0) {
    const line = buffer.slice(0, index).replace(/\\r$/, "");
    buffer = buffer.slice(index + 1);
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

let server: ChildProcess | undefined;
let worker: ChildProcess | undefined;
let root = "";
let url = "";
let launchSpec = "";
let nativeLog = "";
let helperDir = "";
let helperBinary = "";

const readNativeLog = () => {
  try {
    return readFileSync(nativeLog, "utf8");
  } catch {
    return "";
  }
};

async function openTerminal(page: Page) {
  await page.goto(url);
  await expect(page.getByTestId("open-terminal")).toBeVisible();
  await page.getByTestId("open-terminal").click();
  await expect(page.getByTestId("terminal-dialog")).toBeVisible();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接");
}

test.beforeAll(() => {
  mkdirSync(path.join(base, "work"), { recursive: true });
  execFileSync("go", ["build", "-o", binary, "./cmd/agentrepo"], {
    cwd: base,
    stdio: "inherit",
  });

  helperDir = mkdtempSync(path.join(os.tmpdir(), "agentrepo-size-helper-"));
  const source = path.join(helperDir, "main.go");
  writeFileSync(source, SIZE_HELPER);
  helperBinary = path.join(helperDir, "size-helper.exe");
  execFileSync("go", ["build", "-o", helperBinary, source], {
    cwd: base,
    stdio: "inherit",
  });
});

test.afterAll(() => {
  if (helperDir) rmSync(helperDir, { recursive: true, force: true });
});

test.beforeEach(async () => {
  root = mkdtempSync(path.join(os.tmpdir(), "agentrepo-input-"));
  const codex = path.join(root, "codex");
  const claude = path.join(root, "claude");
  const data = path.join(root, "data");
  const cwd = path.join(root, "输入工作区");
  mkdirSync(cwd, { recursive: true });
  mkdirSync(claude, { recursive: true });
  const sessionDir = path.join(codex, "sessions", "2026", "10", "31");
  mkdirSync(sessionDir, { recursive: true });

  const records = [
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
  ];
  writeFileSync(
    path.join(sessionDir, "rollout-input.jsonl"),
    records.map((record) => JSON.stringify(record)).join("\n") + "\n",
  );
  writeFileSync(
    path.join(codex, "session_index.jsonl"),
    JSON.stringify({ id: nativeID, thread_name: "网页输入测试会话" }) + "\n",
  );

  const fakeAgent = path.join(root, "fake-agent.cjs");
  writeFileSync(fakeAgent, FAKE_AGENT);

  // Same key derivation as the catalog, so LaunchStatus discovers this launch
  // from /api/status instead of starting a second terminal.
  const key = createHash("sha256")
    .update("codex:" + nativeID)
    .digest("hex")
    .slice(0, 32);
  launchSpec = path.join(data, "launches", launchID + ".json");
  mkdirSync(path.dirname(launchSpec), { recursive: true });
  writeFileSync(
    launchSpec,
    JSON.stringify({
      id: launchID,
      key,
      agent: "codex",
      sessionId: nativeID,
      cwd,
      home: codex,
      executable: process.execPath,
      args: [fakeAgent, helperBinary],
      writable: false,
      created: new Date().toISOString(),
    }),
  );

  nativeLog = path.join(root, "native.log");
  const output = createWriteStream(nativeLog);
  worker = spawn(binary, ["__terminal", launchSpec], {
    windowsHide: true,
    env: { ...process.env, AGENTREPO_WORKER_STDIO: "1" },
    stdio: ["pipe", "pipe", "pipe"],
  });
  worker.stdout!.pipe(output);
  worker.stderr!.pipe(output);

  server = spawn(
    binary,
    [
      "--port",
      "0",
      "--data-dir",
      data,
      // Test-only: keep any terminal this harness ever opens off the desktop.
      "--hidden-terminal",
      "--codex-home",
      codex,
      "--claude-home",
      claude,
    ],
    { windowsHide: true, stdio: ["ignore", "pipe", "pipe"] },
  );
  let logs = "";
  server.stdout!.on("data", (chunk) => (logs += chunk.toString()));
  server.stderr!.on("data", (chunk) => (logs += chunk.toString()));
  for (let i = 0; i < 300; i++) {
    const match = logs.match(/http:\/\/127\.0\.0\.1:\d+/);
    if (match) {
      url = match[0];
      break;
    }
    if (server.exitCode !== null) {
      throw new Error("AgentRepo exited before listening:\n" + logs);
    }
    await delay(100);
  }
  if (!url) throw new Error("AgentRepo did not start:\n" + logs);

  const endpoint = launchSpec.replace(/\.json$/, ".endpoint");
  const state = launchSpec.replace(/\.json$/, ".state");
  for (let i = 0; i < 300; i++) {
    if (existsSync(endpoint) && existsSync(state)) {
      try {
        const parsed = JSON.parse(readFileSync(state, "utf8")) as {
          status?: string;
        };
        if (
          parsed.status === "running" &&
          readNativeLog().includes("FAKE-READY")
        ) {
          return;
        }
      } catch {
        // The worker may still be replacing the state file; retry.
      }
    }
    await delay(100);
  }
  throw new Error("worker terminal did not become ready:\n" + readNativeLog());
});

test.afterEach(async () => {
  if (worker && worker.exitCode === null) {
    try {
      worker.stdin?.write("quit\r");
    } catch {
      // The stdin pipe may already be gone after an interrupt test.
    }
    await delay(300);
    if (worker.exitCode === null) {
      if (process.platform === "win32" && worker.pid) {
        spawnSync("taskkill", ["/pid", String(worker.pid), "/T", "/F"], {
          windowsHide: true,
        });
      }
      worker.kill();
    }
  }
  if (server && server.exitCode === null) {
    server.kill();
    await new Promise<void>((resolve) => server!.once("exit", () => resolve()));
  }
  if (root) rmSync(root, { recursive: true, force: true });
  worker = undefined;
  server = undefined;
  url = "";
  root = "";
});

test("默认只读；显式开启后键盘与粘贴进入 PTY，切回只读立即停止", async ({
  page,
}) => {
  await openTerminal(page);
  const terminal = page.locator(".xterm-rows");
  await expect(page.getByTestId("terminal-status")).toContainText(
    "已连接 · 只读",
  );
  await expect(page.getByTestId("input-state")).toHaveText("只读");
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
  await expect(page.getByTestId("input-state")).toContainText("你可以输入");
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
  await expect(page.getByTestId("input-state")).toHaveText("只读");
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
  await expect(page.getByTestId("input-state")).toContainText("你可以输入");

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

test("尺寸显式作用于共享 PTY，并说明不自动跟随原生窗口", async ({ page }) => {
  await openTerminal(page);
  await expect(page.getByTestId("size-note")).toContainText(
    "不会自动跟随原生窗口",
  );
  await expect(page.getByTestId("size-note")).toContainText("原生窗口拖拽");

  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("input-state")).toContainText("你可以输入");
  const sizeLabel = page.getByTestId("terminal-size");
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
  await expect(page.getByTestId("input-state")).toContainText("你可以输入");
  await expect(second.getByTestId("input-state")).toContainText(
    "另一个窗口正在输入",
  );
  await expect(second.getByTestId("terminal-mode-reason")).toContainText(
    "另一个窗口正在输入",
  );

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
  await page.getByTestId("close-terminal").click();
  await expect(second.getByTestId("input-state")).toContainText("你可以输入");
  await second.locator(".terminal-host").click();
  await second.keyboard.type("from-second\r");
  await expect(second.locator(".xterm-rows")).toContainText("ECHO:from-second");
  await second.close();
});
