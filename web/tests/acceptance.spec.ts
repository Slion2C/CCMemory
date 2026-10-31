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

// Ticket #15: the M1.0 acceptance package. This spec drives the real Go
// service (HTTP + WebSocket proxy + worker) against synthetic native homes.
// The "Agent" is a Node echo program behind a real ConPTY; no model, no Codex,
// no Claude install and no login are involved. The seven describe-level
// scenarios mirror docs/acceptance-m1.0.md and must stay runnable with
// `npx playwright test tests/acceptance.spec.ts`.
//
// The real-Agent checklist in that document is deliberately separate: a PTY
// echo fake cannot prove native login/approval/sandbox, native resume fidelity
// or real JSONL growth.
const base = path.resolve("..");
const binary = path.join(
  base,
  "work",
  process.platform === "win32" ? "agentrepo-e2e.exe" : "agentrepo-e2e",
);

const mainID = "11111111-1111-4111-8111-111111111111";
const staleID = "22222222-2222-4222-8222-222222222222";
const claudeID = "33333333-3333-4333-8333-333333333333";
const unsupportedID = "44444444-4444-4444-8444-444444444444";
const mainLaunchID = "a1b2c3d4e5f60718293a4b5c6d7e8f90";
const staleLaunchID = "0f1e2d3c4b5a69788796a5b4c3d2e1f0";

const delay = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

// A fake Agent that behaves like a long-running CLI: it echoes lines, reports
// the shared PTY size on demand and turns Ctrl+C into a visible interruption.
// It has no model, no network and no native home access.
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

// Windows console window size, printed to the inherited console so the shared
// PTY (and therefore the browser) observes the real post-resize dimensions.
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
let data = "";
let codexHome = "";
let claudeHome = "";
let mainCWD = "";
let staleCWD = "";
let claudeCWD = "";
let mainTranscript = "";
let claudeTranscript = "";
let mainHash = "";
let claudeHash = "";
let url = "";
let launchSpec = "";
let staleSpec = "";
let nativeLog = "";
let helperDir = "";

const hash = (file: string) =>
  createHash("sha256").update(readFileSync(file)).digest("hex");

const readNativeLog = () => {
  try {
    return readFileSync(nativeLog, "utf8");
  } catch {
    return "";
  }
};

const mainKey = createHash("sha256")
  .update("codex:" + mainID)
  .digest("hex")
  .slice(0, 32);
const staleKey = createHash("sha256")
  .update("codex:" + staleID)
  .digest("hex")
  .slice(0, 32);

type LaunchRecord = {
  id: string;
  key: string;
  status: string;
  error?: string;
};

async function launches(): Promise<LaunchRecord[]> {
  const response = await fetch(url + "/api/status");
  const body = (await response.json()) as { launches?: LaunchRecord[] };
  return body.launches ?? [];
}

async function launchesForKey(key: string): Promise<LaunchRecord[]> {
  return (await launches()).filter((launch) => launch.key === key);
}

function mainCard(page: Page) {
  return page.getByTestId("session-card").filter({ hasText: "验收主会话" });
}

function staleCard(page: Page) {
  return page.getByTestId("session-card").filter({ hasText: "验收未知会话" });
}

function claudeCard(page: Page) {
  return page.getByTestId("session-card").filter({ hasText: "Claude 验收会话" });
}

async function openTerminal(page: Page) {
  await page.goto(url);
  await expect(mainCard(page).getByTestId("open-terminal")).toBeVisible();
  await mainCard(page).getByTestId("open-terminal").click();
  await expect(page.getByTestId("terminal-dialog")).toBeVisible();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接");
}

function writeCodexTranscript(file: string, records: Array<Record<string, unknown>>) {
  mkdirSync(path.dirname(file), { recursive: true });
  writeFileSync(
    file,
    records.map((record) => JSON.stringify(record)).join("\n") + "\n",
  );
}

function claudeRecord(
  type: string,
  extra: Record<string, unknown> = {},
): Record<string, unknown> {
  return {
    type,
    sessionId: claudeID,
    cwd: claudeCWD,
    isSidechain: false,
    timestamp: "2026-10-31T10:00:00Z",
    ...extra,
  };
}

test.describe.configure({ mode: "serial" });

test.describe("M1.0 端到端验收（合成原生记录 + PTY 回显，不调用模型）", () => {
  test.beforeAll(async () => {
    mkdirSync(path.join(base, "work"), { recursive: true });
    execFileSync("go", ["build", "-o", binary, "./cmd/agentrepo"], {
      cwd: base,
      stdio: "inherit",
    });

    helperDir = mkdtempSync(path.join(os.tmpdir(), "agentrepo-acceptance-size-"));
    const helperSource = path.join(helperDir, "main.go");
    writeFileSync(helperSource, SIZE_HELPER);
    const helperBinary = path.join(helperDir, "size-helper.exe");
    execFileSync("go", ["build", "-o", helperBinary, helperSource], {
      cwd: base,
      stdio: "inherit",
    });

    root = mkdtempSync(path.join(os.tmpdir(), "agentrepo-acceptance-"));
    codexHome = path.join(root, "codex");
    claudeHome = path.join(root, "claude");
    data = path.join(root, "data");
    // All three working directories share the basename "app": grouping must key
    // on the complete path, never on the basename.
    mainCWD = path.join(root, "workspaces", "alpha", "app");
    claudeCWD = path.join(root, "workspaces", "beta", "app");
    staleCWD = path.join(root, "workspaces", "gamma", "app");
    for (const dir of [mainCWD, claudeCWD, staleCWD, claudeHome, data]) {
      mkdirSync(dir, { recursive: true });
    }

    const sessionDir = path.join(codexHome, "sessions", "2026", "10", "31");
    mainTranscript = path.join(sessionDir, "rollout-acceptance-main.jsonl");

    // A conversation larger than the 2 MiB history window: displayable
    // messages alternate with large bookkeeping records the reader skips. The
    // reasoning record must never appear in the readable history.
    const records: Array<Record<string, unknown>> = [
      { type: "session_meta", payload: { id: mainID, cwd: mainCWD } },
      {
        type: "response_item",
        timestamp: "2026-10-31T09:59:00Z",
        payload: {
          type: "message",
          role: "user",
          content: [{ type: "input_text", text: "验收：目录、历史与终端" }],
        },
      },
      {
        type: "response_item",
        timestamp: "2026-10-31T09:59:30Z",
        payload: {
          type: "message",
          role: "assistant",
          content: [{ type: "output_text", text: "验收开始。" }],
        },
      },
      {
        type: "response_item",
        timestamp: "2026-10-31T09:59:40Z",
        payload: {
          type: "reasoning",
          content: [{ type: "reasoning_text", text: "内部推理：不应出现在历史视图" }],
        },
      },
    ];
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
              text: `边界消息 ${i}`,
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
    writeCodexTranscript(mainTranscript, records);
    writeFileSync(
      path.join(codexHome, "session_index.jsonl"),
      JSON.stringify({ id: mainID, thread_name: "验收主会话" }) + "\n",
    );

    // A second Codex session with no worker: the unknown-state scenario points
    // a hand-seeded running record at it.
    writeCodexTranscript(path.join(sessionDir, "rollout-acceptance-stale.jsonl"), [
      { type: "session_meta", payload: { id: staleID, cwd: staleCWD } },
      {
        type: "response_item",
        timestamp: "2026-10-31T10:00:00Z",
        payload: {
          type: "message",
          role: "user",
          content: [{ type: "input_text", text: "验收未知会话" }],
        },
      },
    ]);

    // A Claude session with an internal thinking block. The title comes from a
    // custom-title record, and thinking must stay out of the readable history.
    const claudeDir = path.join(claudeHome, "projects", "acceptance");
    mkdirSync(claudeDir, { recursive: true });
    claudeTranscript = path.join(claudeDir, claudeID + ".jsonl");
    writeFileSync(
      claudeTranscript,
      [
        JSON.stringify(claudeRecord("custom-title", { customTitle: "Claude 验收会话" })),
        JSON.stringify(
          claudeRecord("user", {
            message: {
              role: "user",
              content: [{ type: "text", text: "Claude 验收提示" }],
            },
          }),
        ),
        JSON.stringify(
          claudeRecord("assistant", {
            message: {
              role: "assistant",
              content: [
                { type: "thinking", thinking: "Claude 内部思考" },
                { type: "text", text: "Claude 可见回答" },
              ],
            },
          }),
        ),
      ].join("\n") + "\n",
    );

    mainHash = hash(mainTranscript);
    claudeHash = hash(claudeTranscript);

    // Ticket #9/#10 headless seam: the test process starts one real worker with
    // piped stdio, so it can type on the "native" side and prove that both the
    // browser and the native stream are the same PTY. No model is called.
    const fakeAgent = path.join(root, "fake-agent.cjs");
    writeFileSync(fakeAgent, FAKE_AGENT);
    launchSpec = path.join(data, "launches", mainLaunchID + ".json");
    mkdirSync(path.dirname(launchSpec), { recursive: true });
    writeFileSync(
      launchSpec,
      JSON.stringify({
        id: mainLaunchID,
        key: mainKey,
        agent: "codex",
        sessionId: mainID,
        cwd: mainCWD,
        home: codexHome,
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
        // Test-only: keep the fake Agent off the desktop.
        "--hidden-terminal",
        "--codex-home",
        codexHome,
        "--claude-home",
        claudeHome,
        // The duplicate-open scenario reaches Build/Resolve before the
        // mutually-exclusive registry check, so point both Agents at the fake
        // program instead of depending on a real install.
        "--codex-bin",
        fakeAgent,
        "--claude-bin",
        fakeAgent,
      ],
      { windowsHide: true, stdio: ["ignore", "pipe", "pipe"] },
    );

    let logs = "";
    server.stderr!.on("data", (chunk) => (logs += chunk.toString()));
    server.stdout!.on("data", (chunk) => (logs += chunk.toString()));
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
          if (parsed.status === "running" && readNativeLog().includes("FAKE-READY")) {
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

  test.afterAll(async () => {
    if (worker && worker.exitCode === null) {
      try {
        worker.stdin?.write("quit\r");
      } catch {
        // The stdin pipe may already be gone after an interrupt test.
      }
      await delay(400);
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
    if (root) {
      for (let attempt = 0; attempt < 10; attempt++) {
        try {
          rmSync(root, { recursive: true, force: true });
          break;
        } catch {
          await delay(200);
        }
      }
    }
    if (helperDir) rmSync(helperDir, { recursive: true, force: true });
  });

  test("目录：按完整路径分组，原样显示路径与原生 ID，并标注 Agent", async ({
    page,
  }) => {
    await page.goto(url);
    await expect(page.getByRole("heading", { name: "本地会话" })).toBeVisible();
    await expect(page.getByTestId("session-card")).toHaveCount(3);

    // Three projects, all named "app" on disk: only the complete native path is
    // a safe grouping key.
    const groups = page.getByTestId("project-group");
    await expect(groups).toHaveCount(3);
    const headings = await page.getByTestId("project-path").allTextContents();
    expect([...headings].sort()).toEqual([mainCWD, claudeCWD, staleCWD].sort());
    expect(new Set(headings.map((item) => path.basename(item))).size).toBe(1);

    for (const group of await groups.all()) {
      const heading = await group.getByTestId("project-path").textContent();
      await expect(group.getByTestId("session-card")).toHaveCount(1);
      await expect(group.getByTestId("session-cwd")).toHaveText(heading!);
    }

    // Native paths and UUIDs are displayed verbatim, not shortened or hashed.
    await expect(mainCard(page).getByTestId("session-cwd")).toHaveText(mainCWD);
    await expect(mainCard(page).getByTestId("session-id")).toHaveText(mainID);
    await expect(claudeCard(page).getByTestId("session-cwd")).toHaveText(claudeCWD);
    await expect(claudeCard(page).getByTestId("session-id")).toHaveText(claudeID);
    await expect(staleCard(page).getByTestId("session-id")).toHaveText(staleID);

    // The two Agent labels are user-facing names, not raw enum values.
    await expect(mainCard(page).locator(".agent-badge")).toHaveText("Codex");
    await expect(claudeCard(page).locator(".agent-badge")).toHaveText("Claude Code");

    // Grouping is local path grouping, not a cross-device repository identity.
    await expect(page.getByTestId("grouping-note")).toContainText("本机原生工作路径");
    await expect(page.getByTestId("grouping-note")).toContainText("不代表跨设备");

    expect(hash(mainTranscript)).toBe(mainHash);
  });

  test("目录：搜索按标题、工作路径与原生 ID 命中，未命中给出空状态", async ({
    page,
    request,
  }) => {
    await page.goto(url);
    const input = page.getByTestId("search-input");

    // Title hit (CJK).
    await input.fill("验收主会话");
    await expect(page.getByTestId("session-card")).toHaveCount(1);
    await expect(page.getByTestId("session-title")).toHaveText("验收主会话");

    // Native working-path hit, case-insensitive.
    await input.fill("ALPHA");
    await expect(page.getByTestId("session-card")).toHaveCount(1);
    await expect(page.getByTestId("project-path")).toHaveText(mainCWD);

    // Native session ID hit.
    await input.fill(mainID);
    await expect(page.getByTestId("session-card")).toHaveCount(1);
    await expect(page.getByTestId("session-id")).toHaveText(mainID);

    // Miss: a normal empty result with the query echoed, never an error.
    await input.fill("不存在的验收会话zzz");
    const empty = page.getByTestId("search-empty");
    await expect(empty).toBeVisible();
    await expect(empty).toContainText("没有匹配的会话");
    await expect(empty).toContainText("不存在的验收会话zzz");
    await expect(page.getByTestId("session-card")).toHaveCount(0);
    await expect(page.locator(".banner.error")).toHaveCount(0);

    // Clearing restores the full view.
    await page.getByTestId("search-clear").click();
    await expect(page.getByTestId("session-card")).toHaveCount(3);

    // The same matching is server-side, so it can be asserted without a browser.
    const byPath = (await (
      await request.get(url + "/api/sessions?q=" + encodeURIComponent("ALPHA"))
    ).json()) as { sessions: Array<{ id: string }> };
    expect(byPath.sessions.map((session) => session.id)).toEqual([mainID]);
    const miss = (await (
      await request.get(url + "/api/sessions?q=" + encodeURIComponent("zzz"))
    ).json()) as { sessions: Array<{ id: string }> };
    expect(miss.sessions).toEqual([]);

    expect(hash(mainTranscript)).toBe(mainHash);
  });

  test("历史：先开最新一页，再向前翻页，跨页不重复不丢失，思考内容不显示", async ({
    page,
  }) => {
    await page.goto(url);
    await mainCard(page).click();

    const panel = page.getByTestId("history-panel");
    await expect(panel).toBeVisible();
    await expect(panel.getByRole("heading", { name: "验收主会话" })).toBeVisible();

    // The newest page is bounded by the 2 MiB window: it ends at the newest
    // message and does not already carry the oldest ones.
    await expect(panel.getByText("边界消息 59", { exact: true })).toBeVisible();
    await expect(panel.getByText("边界消息 0", { exact: true })).toHaveCount(0);
    await expect(panel.getByTestId("load-older")).toBeVisible();

    const newest = await panel.getByTestId("history-text").allTextContents();
    expect(new Set(newest).size).toBe(newest.length);

    // Walk backwards until the reader says there is no older page left.
    for (let i = 0; i < 5; i++) {
      if ((await panel.getByTestId("load-older").count()) === 0) break;
      const before = (await panel.getByTestId("history-text").allTextContents())
        .length;
      await panel.getByTestId("load-older").click();
      await expect
        .poll(
          async () =>
            (await panel.getByTestId("history-text").allTextContents()).length,
        )
        .toBeGreaterThan(before);
    }
    await expect(panel.getByTestId("load-older")).toHaveCount(0);
    await expect(panel.getByText("已经到最早一条记录")).toBeVisible();

    // No loss and no duplicate at either page boundary: every message the
    // fixture wrote appears exactly once.
    const all = await panel.getByTestId("history-text").allTextContents();
    const expected = [
      "验收：目录、历史与终端",
      "验收开始。",
      ...Array.from({ length: 60 }, (_, i) => `边界消息 ${i}`),
    ];
    expect(all).toHaveLength(expected.length);
    expect(new Set(all).size).toBe(all.length);
    expect([...all].sort()).toEqual([...expected].sort());

    // Codex reasoning is intentionally filtered out of the readable view.
    await expect(panel).not.toContainText("内部推理");

    // Claude thinking blocks are filtered the same way; the visible answer
    // remains readable.
    await panel.getByRole("button", { name: "关闭对话历史" }).click();
    await claudeCard(page).click();
    const claudePanel = page.getByTestId("history-panel");
    await expect(claudePanel.getByText("Claude 可见回答", { exact: true })).toBeVisible();
    await expect(claudePanel).not.toContainText("Claude 内部思考");

    // Both transcript files stayed byte-identical.
    expect(hash(mainTranscript)).toBe(mainHash);
    expect(hash(claudeTranscript)).toBe(claudeHash);
  });

  test("终端共享：浏览器与原生 Worker 看到同一个 PTY 的输出，默认只读", async ({
    page,
  }) => {
    await openTerminal(page);
    const terminal = page.locator(".xterm-rows");

    await expect(page.getByTestId("terminal-status")).toContainText("已连接 · 只读");
    await expect(terminal).toContainText("FAKE-READY");
    await expect(page.getByTestId("input-toggle")).toHaveAttribute(
      "aria-checked",
      "false",
    );
    await expect(page.getByTestId("send-ctrl-c")).toBeDisabled();

    // Typing on the "native" side reaches the one shared PTY, and the browser
    // observes the exact same output the native worker received.
    worker!.stdin!.write("native-shared-marker\r");
    await expect(terminal).toContainText("ECHO:native-shared-marker");
    await expect.poll(readNativeLog).toContain("ECHO:native-shared-marker");

    // The browser is an observation window by default: UI typing never reaches
    // the PTY until the explicit switch is turned on.
    await page.locator(".terminal-host").click();
    await page.keyboard.type("browser-readonly-marker\r");
    await page.waitForTimeout(700);
    await expect(terminal).not.toContainText("ECHO:browser-readonly-marker");
    expect(readNativeLog()).not.toContain("ECHO:browser-readonly-marker");

    // Closing the browser view does not stop the native worker.
    await page.getByTestId("close-terminal").click();
    await expect(page.getByTestId("terminal-dialog")).toHaveCount(0);
    worker!.stdin!.write("after-close-marker\r");
    await expect.poll(readNativeLog).toContain("ECHO:after-close-marker");
    const records = await launchesForKey(mainKey);
    expect(records.find((launch) => launch.id === mainLaunchID)?.status).toBe(
      "running",
    );

    expect(hash(mainTranscript)).toBe(mainHash);
  });

  test("输入开关：开启后键盘进入 PTY，Ctrl+C 中断，尺寸生效，切回只读立即阻断", async ({
    page,
  }) => {
    await openTerminal(page);
    const panel = page.getByTestId("terminal-dialog");
    const terminal = page.locator(".xterm-rows");

    // Read-only is the default at both UI and protocol level.
    await expect(page.getByTestId("input-state")).toHaveText("只读");
    await page.locator(".terminal-host").click();
    await page.keyboard.type("blocked-before-toggle\r");
    await page.waitForTimeout(700);
    await expect(terminal).not.toContainText("ECHO:blocked-before-toggle");
    expect(readNativeLog()).not.toContain("ECHO:blocked-before-toggle");

    // Explicit switch on.
    await page.getByTestId("input-toggle").click();
    await expect(page.getByTestId("input-toggle")).toHaveAttribute(
      "aria-checked",
      "true",
    );
    await expect(page.getByTestId("input-state")).toContainText("你可以输入");
    await expect(page.getByTestId("terminal-status")).toContainText("网页输入已开启");
    await expect(page.getByTestId("send-ctrl-c")).toBeEnabled();

    // Typing reaches the shared PTY (native log and browser both observe it).
    await page.locator(".terminal-host").click();
    await page.keyboard.type("accept-input-marker\r");
    await expect(terminal).toContainText("ECHO:accept-input-marker");
    await expect.poll(readNativeLog).toContain("ECHO:accept-input-marker");

    // Ctrl+C sends 0x03 and interrupts the running Agent.
    await page.locator(".terminal-host").click();
    await page.keyboard.type("sleep\r");
    await expect(terminal).toContainText("SLEEPING");
    await page.getByTestId("send-ctrl-c").click();
    await expect(terminal).toContainText("CTRL-C-INTERRUPTED");
    await expect.poll(readNativeLog).toContain("CTRL-C-INTERRUPTED");

    // The Agent survives the interrupt and still answers input.
    await page.locator(".terminal-host").click();
    await page.keyboard.type("after-interrupt-marker\r");
    await expect(terminal).toContainText("ECHO:after-interrupt-marker");

    // An explicit size request is applied to the shared PTY, and the Agent
    // reports the applied dimensions through the same PTY.
    const sizeLabel = page.getByTestId("terminal-size");
    await expect(sizeLabel).toBeVisible();
    let cols = Number(await sizeLabel.getAttribute("data-cols"));
    let rows = Number(await sizeLabel.getAttribute("data-rows"));
    expect(cols).toBeGreaterThan(0);
    expect(rows).toBeGreaterThan(0);
    await page.locator(".terminal-host").click();
    await page.keyboard.type("size\r");
    await expect(terminal).toContainText(`SIZE:${cols} ${rows}`);

    // A browser viewport change alone does not touch the shared PTY.
    await page.setViewportSize({ width: 980, height: 720 });
    await page.waitForTimeout(400);
    await expect(sizeLabel).toHaveAttribute("data-cols", String(cols));

    await page.getByTestId("resize-terminal").click();
    await expect
      .poll(async () => Number(await sizeLabel.getAttribute("data-cols")))
      .not.toBe(cols);
    cols = Number(await sizeLabel.getAttribute("data-cols"));
    rows = Number(await sizeLabel.getAttribute("data-rows"));
    await page.locator(".terminal-host").click();
    await page.keyboard.type("size\r");
    await expect(terminal).toContainText(`SIZE:${cols} ${rows}`);

    // Switching back to read-only blocks input immediately.
    await page.getByTestId("input-toggle").click();
    await expect(page.getByTestId("input-state")).toHaveText("只读");
    await expect(page.getByTestId("terminal-status")).toContainText("已连接 · 只读");
    await page.locator(".terminal-host").click();
    await page.keyboard.type("blocked-after-off\r");
    await page.waitForTimeout(700);
    await expect(terminal).not.toContainText("ECHO:blocked-after-off");
    expect(readNativeLog()).not.toContain("ECHO:blocked-after-off");

    // Leave the launch-level input switch off for the following scenarios.
    await panel.getByTestId("close-terminal").click();
    expect(hash(mainTranscript)).toBe(mainHash);
  });

  test("断线重连：关闭页面后启动保持运行，重开补显最近输出并声明不是完整屏幕快照", async ({
    page,
    context,
  }) => {
    await openTerminal(page);

    // Closing the browser page must not stop the native worker.
    await page.close();
    await expect
      .poll(async () => (await launchesForKey(mainKey))[0]?.status)
      .toBe("running");

    // Output produced while no browser is attached stays in the worker's replay
    // window.
    worker!.stdin!.write("while-closed-marker\r");
    await expect.poll(readNativeLog).toContain("ECHO:while-closed-marker");

    const reopened = await context.newPage();
    await reopened.goto(url);
    await expect(mainCard(reopened).getByTestId("open-terminal")).toBeVisible();
    await mainCard(reopened).getByTestId("open-terminal").click();

    await expect(reopened.getByTestId("terminal-status")).toContainText(
      "已连接 · 只读",
    );
    await expect(reopened.locator(".xterm-rows")).toContainText(
      "ECHO:while-closed-marker",
    );
    // The replay is the recent byte stream, not a reconstructed screen.
    await expect(reopened.getByTestId("terminal-replay")).toContainText(
      "不是完整屏幕快照",
    );
    await expect(reopened.getByTestId("terminal-note")).toContainText("1 MiB");
    await expect(reopened.getByTestId("terminal-note")).toContainText(
      "不是完整屏幕快照",
    );

    // The launch is still the same single running record.
    const records = (await launchesForKey(mainKey)).filter(
      (launch) => launch.status === "opening" || launch.status === "running",
    );
    expect(records).toHaveLength(1);
    expect(records[0].id).toBe(mainLaunchID);

    expect(hash(mainTranscript)).toBe(mainHash);
  });

  test("互斥：运行中的会话重复打开被阻止，且不会产生第二个启动记录", async ({
    page,
    request,
  }) => {
    await page.goto(url);
    await expect(mainCard(page).getByTestId("continue-session")).toBeDisabled();
    await expect(mainCard(page).getByTestId("open-terminal")).toBeVisible();

    const response = await request.post(
      url + "/api/sessions/" + mainKey + "/open",
      { data: {} },
    );
    expect(response.status()).toBe(409);
    const body = (await response.json()) as {
      error: string;
      launchId?: string;
      status?: string;
    };
    expect(body.error).toContain("已在");
    expect(body.launchId).toBe(mainLaunchID);
    expect(body.status).toBe("running");

    const active = (await launchesForKey(mainKey)).filter(
      (launch) => launch.status === "opening" || launch.status === "running",
    );
    expect(active).toHaveLength(1);
    expect(active[0].id).toBe(mainLaunchID);

    expect(hash(mainTranscript)).toBe(mainHash);
  });

  test("未知：无存活锁的 running 记录显示 unknown，确认后解除且不扰动运行中的终端", async ({
    page,
  }) => {
    await page.goto(url);
    await expect(mainCard(page).getByTestId("open-terminal")).toBeVisible();

    // Ticket #12's rule: a worker-written `running` state without a live
    // session lock is unknown, not a reason to restart. Seed exactly that.
    const created = new Date().toISOString();
    staleSpec = path.join(data, "launches", staleLaunchID + ".json");
    mkdirSync(path.dirname(staleSpec), { recursive: true });
    writeFileSync(
      staleSpec,
      JSON.stringify({
        id: staleLaunchID,
        key: staleKey,
        agent: "codex",
        sessionId: staleID,
        cwd: staleCWD,
        home: codexHome,
        executable: process.execPath,
        args: [],
        writable: false,
        created,
      }),
    );
    writeFileSync(
      path.join(data, "launches", staleLaunchID + ".state"),
      JSON.stringify({
        id: staleLaunchID,
        key: staleKey,
        agent: "codex",
        cwd: staleCWD,
        status: "running",
        created,
        updated: created,
      }),
    );

    // A fresh page load picks up the seeded registry record.
    await page.reload();
    const card = staleCard(page);
    await expect(card.getByTestId("launch-status")).toContainText("状态未知", {
      timeout: 15000,
    });
    await expect(card.getByTestId("continue-session")).toBeDisabled();
    await expect(card.getByTestId("acknowledge-launch")).toBeVisible();
    await expect(card.getByTestId("unknown-hint")).toContainText(
      "解除不会结束任何进程",
    );

    expect(
      (await launchesForKey(staleKey)).find(
        (launch) => launch.id === staleLaunchID,
      )?.status,
    ).toBe("unknown");

    // Acknowledging clears only the status; the running main launch is not
    // disturbed and no process is killed.
    await card.getByTestId("acknowledge-launch").click();
    await expect(card.getByTestId("launch-status")).toHaveText(
      "原生终端已退出",
      { timeout: 15000 },
    );
    await expect(card.getByTestId("continue-session")).toBeEnabled();

    const cleared = JSON.parse(
      readFileSync(path.join(data, "launches", staleLaunchID + ".state"), "utf8"),
    ) as { status: string };
    expect(cleared.status).toBe("exited");
    expect((await launches()).find((launch) => launch.id === mainLaunchID)?.status).toBe(
      "running",
    );
    expect((await launches()).find((launch) => launch.id === staleLaunchID)?.status).toBe(
      "exited",
    );

    expect(hash(mainTranscript)).toBe(mainHash);
  });

  test("健壮性：损坏与不支持的原生文件给出扫描提示，且不隐藏有效会话", async ({
    page,
  }) => {
    const sessionDir = path.join(codexHome, "sessions", "2026", "10", "31");
    const corrupt = path.join(sessionDir, "rollout-acceptance-corrupt.jsonl");
    const unsupported = path.join(
      sessionDir,
      "rollout-acceptance-unsupported.jsonl",
    );
    writeFileSync(corrupt, "not json at all\n");
    writeFileSync(
      unsupported,
      [
        JSON.stringify({
          type: "session_meta",
          payload: { id: unsupportedID, cwd: mainCWD },
        }),
        JSON.stringify({
          type: "response_item",
          timestamp: "2026-10-31T10:00:00Z",
          payload: {
            type: "message",
            role: "user",
            content: [{ type: "input_text", text: "不支持的记录会话" }],
          },
        }),
        JSON.stringify({
          type: "future_record",
          timestamp: "2026-10-31T10:01:00Z",
          payload: { shape: "not-known-yet" },
        }),
      ].join("\n") + "\n",
    );

    await page.goto(url);
    await page.getByRole("button", { name: "刷新会话" }).click();

    const banner = page.getByTestId("scan-warnings");
    await expect(banner).toBeVisible();
    await expect(banner).toContainText("扫描提示");
    await expect(banner).toContainText("损坏");
    await expect(banner).toContainText("暂不支持");
    // Warnings are additive: every readable session stays on screen, and the
    // unsupported file is listed as a session with its own warning.
    await expect(page.getByTestId("session-card")).toHaveCount(4);
    await expect(mainCard(page)).toBeVisible();
    await expect(claudeCard(page)).toBeVisible();
    await expect(staleCard(page)).toBeVisible();
    await expect(
      page.getByTestId("session-card").filter({ hasText: "不支持的记录会话" }),
    ).toBeVisible();
    await expect(page.locator(".banner.error")).toHaveCount(0);

    // Removing the synthetic bad files and refreshing clears the warning set.
    rmSync(corrupt, { force: true });
    rmSync(unsupported, { force: true });
    await page.getByRole("button", { name: "刷新会话" }).click();
    await expect(page.getByTestId("scan-warnings")).toHaveCount(0);
    await expect(page.getByTestId("session-card")).toHaveCount(3);
    await expect(mainCard(page)).toBeVisible();

    expect(hash(mainTranscript)).toBe(mainHash);
  });
});
