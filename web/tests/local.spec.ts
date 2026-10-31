import { test, expect } from "@playwright/test";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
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
const launchID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

let server: ChildProcess | undefined;
let worker: ChildProcess | undefined;
let root = "";
let cwd = "";
let sessionDir = "";
let transcript = "";
let shortTranscript = "";
let fullTranscript = "";
let beforeHash = "";
let url = "";
let launchSpec = "";
let nativeLog = "";

const hash = (file: string) =>
  createHash("sha256").update(readFileSync(file)).digest("hex");

const readNativeLog = () => {
  try {
    return readFileSync(nativeLog, "utf8");
  } catch {
    return "";
  }
};

test.beforeAll(async () => {
  mkdirSync(path.join(base, "work"), { recursive: true });
  execFileSync("go", ["build", "-o", binary, "./cmd/agentrepo"], {
    cwd: base,
    stdio: "inherit",
  });

  root = mkdtempSync(path.join(os.tmpdir(), "agentrepo-e2e-"));
  const codex = path.join(root, "codex");
  const claude = path.join(root, "claude");
  const data = path.join(root, "data");
  cwd = path.join(root, "工作区", "sample-project");
  sessionDir = path.join(codex, "sessions", "2026", "10", "31");
  mkdirSync(sessionDir, { recursive: true });
  mkdirSync(cwd, { recursive: true });
  mkdirSync(claude, { recursive: true });

  transcript = path.join(sessionDir, "rollout-e2e.jsonl");
  const records: Array<Record<string, unknown>> = [
    { type: "session_meta", payload: { id: nativeID, cwd } },
    {
      type: "response_item",
      timestamp: "2026-10-31T10:00:00Z",
      payload: {
        type: "message",
        role: "user",
        content: [{ type: "input_text", text: "端到端目录会话" }],
      },
    },
    {
      type: "response_item",
      timestamp: "2026-10-31T10:01:00Z",
      payload: {
        type: "message",
        role: "assistant",
        content: [{ type: "output_text", text: "这是合成数据，不调用模型。" }],
      },
    },
  ];
  shortTranscript =
    records.map((record) => JSON.stringify(record)).join("\n") + "\n";

  // The conversation crosses the 2 MiB history window: displayable messages
  // are interleaved with large records that the reader intentionally ignores,
  // so paging is exercised without bloating the rendered page.
  for (let i = 0; i < 60; i++) {
    records.push({
      type: "response_item",
      timestamp: "2026-10-31T10:02:00Z",
      payload: {
        type: "message",
        role: i % 2 === 0 ? "user" : "assistant",
        content: [
          {
            type: i % 2 === 0 ? "input_text" : "output_text",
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
  fullTranscript =
    records.map((record) => JSON.stringify(record)).join("\n") + "\n";
  writeFileSync(transcript, fullTranscript);
  writeFileSync(
    path.join(codex, "session_index.jsonl"),
    JSON.stringify({ id: nativeID, thread_name: "原生标题（端到端）" }) + "\n",
  );
  beforeHash = hash(transcript);

  // Ticket #9: a real worker owns the single PTY while the service proxies its
  // loopback channel. The worker runs with piped stdio (the headless seam) so
  // the test can also type on the "native" side and prove both views share one
  // process. No model is called: the fake agent is a tiny echo script.
  const echo = path.join(root, "echo.cjs");
  writeFileSync(
    echo,
    "process.stdout.write('FAKE-READY\\r\\n');" +
      "require('node:readline').createInterface({input:process.stdin})" +
      ".on('line',(s)=>{if(s.trim()==='quit')process.exit(0);console.log('ECHO:'+s.trim());});",
  );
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
      args: [echo],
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
      codex,
      "--claude-home",
      claude,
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
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  if (!url) throw new Error("AgentRepo did not start:\n" + logs);

  // The launch is only discoverable by the UI once the worker reports running
  // and has published its loopback endpoint.
  const endpoint = launchSpec.replace(/\.json$/, ".endpoint");
  const state = launchSpec.replace(/\.json$/, ".state");
  for (let i = 0; i < 300; i++) {
    if (existsSync(endpoint) && existsSync(state)) {
      try {
        const value = JSON.parse(readFileSync(state, "utf8")) as {
          status?: string;
        };
        if (value.status === "running" && readNativeLog().includes("FAKE-READY")) {
          return;
        }
      } catch {
        // The worker may still be replacing the state file; retry.
      }
    }
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  throw new Error("worker terminal did not become ready:\n" + readNativeLog());
});

test.afterAll(async () => {
  if (worker && worker.exitCode === null) {
    worker.stdin?.write("quit\r");
    await new Promise((resolve) => setTimeout(resolve, 400));
    if (worker.exitCode === null) worker.kill();
  }
  if (server && server.exitCode === null) {
    server.kill();
    await new Promise((resolve) => server!.once("exit", resolve));
  }
  if (root) rmSync(root, { recursive: true, force: true });
});

test("按项目列出 Codex 会话，路径与原生 ID 原样显示", async ({ page, request }) => {
  await page.goto(url);

  await expect(page.getByRole("heading", { name: "本地会话" })).toBeVisible();
  await expect(page.getByTestId("project-path")).toHaveText(cwd);
  await expect(page.getByTestId("session-title")).toHaveText("原生标题（端到端）");
  await expect(page.getByTestId("session-cwd")).toHaveText(cwd);
  await expect(page.getByTestId("session-id")).toHaveText(nativeID);
  await expect(page.getByTestId("session-size")).toContainText("B");

  const response = await request.get(url + "/api/sessions");
  expect(response.status()).toBe(200);
  const body = (await response.json()) as {
    sessions: Array<Record<string, unknown>>;
  };
  expect(body.sessions).toHaveLength(1);
  expect(body.sessions[0].project).toBe(cwd);
  expect(body.sessions[0].cwd).toBe(cwd);
  expect(body.sessions[0].id).toBe(nativeID);
  expect(Number.isNaN(Date.parse(String(body.sessions[0].updated)))).toBe(false);
  expect(Number(body.sessions[0].size)).toBeGreaterThan(0);

  // Non-JSON writes are rejected even through a real browser-side client.
  const rejected = await request.post(url + "/api/refresh", {
    headers: { "Content-Type": "text/plain" },
    data: "{}",
  });
  expect(rejected.status()).toBe(415);

  // The native transcript is byte-identical after listing and scanning.
  expect(hash(transcript)).toBe(beforeHash);
});

test("点击会话打开历史面板，并向前分页且不重复", async ({ page }) => {
  await page.goto(url);

  await page.getByTestId("session-card").click();
  const panel = page.getByTestId("history-panel");
  await expect(panel).toBeVisible();
  await expect(panel.getByText("历史消息第 59 条", { exact: false })).toBeVisible();
  await expect(page.getByTestId("load-older")).toBeVisible();

  const latestTexts = await page.getByTestId("history-text").allTextContents();
  // The newest page is bounded by the byte window, so the oldest record is not
  // loaded yet and no record is repeated within a page.
  expect(latestTexts.some((text) => text.includes("历史消息第 0 条"))).toBe(false);
  expect(new Set(latestTexts).size).toBe(latestTexts.length);

  // Reading at the top of the panel: prepending must keep the visible records
  // in place instead of jumping to the new content.
  await page
    .getByTestId("history-body")
    .evaluate((element) => ((element as HTMLElement).scrollTop = 0));
  await page.getByTestId("load-older").click();
  await expect(page.getByText("历史消息第 0 条", { exact: false })).toBeVisible();

  const allTexts = await page.getByTestId("history-text").allTextContents();
  expect(new Set(allTexts).size).toBe(allTexts.length);
  expect(allTexts.slice(allTexts.length - latestTexts.length)).toEqual(latestTexts);
  const scrollTop = await page
    .getByTestId("history-body")
    .evaluate((element) => element.scrollTop);
  expect(scrollTop).toBeGreaterThan(100);

  expect(hash(transcript)).toBe(beforeHash);
});

test("历史游标失效时重置到最新一页并给出提示", async ({ page }) => {
  await page.goto(url);
  await page.getByTestId("session-card").click();
  await expect(page.getByTestId("load-older")).toBeVisible();
  await expect(page.getByText("历史消息第 59 条", { exact: false })).toBeVisible();

  // Simulate the native writer replacing the transcript between pages.
  writeFileSync(transcript, shortTranscript);
  await page.getByTestId("load-older").click();

  await expect(page.getByTestId("history-notice")).toContainText("已回到最新一页");
  await expect(page.getByTestId("load-older")).toHaveCount(0);
  await expect(page.getByText("端到端目录会话", { exact: false })).toBeVisible();
  await expect(page.getByText("历史消息第 59 条", { exact: false })).toHaveCount(0);

  // Restore the long transcript: this case only simulated a writer replacing
  // the file, and later cases still assert the original bytes are untouched.
  writeFileSync(transcript, fullTranscript);
  expect(hash(transcript)).toBe(beforeHash);
});

test("重命名、收藏、隐藏与恢复会保存管理属性", async ({ page }) => {
  await page.goto(url);
  await expect(page.getByTestId("session-card")).toHaveCount(1);

  // Inline rename.
  await page.getByTestId("rename-button").click();
  await page.getByTestId("rename-input").fill("我的端到端会话");
  await page.getByTestId("rename-input").press("Enter");
  await expect(page.getByTestId("session-title")).toHaveText(
    "我的端到端会话",
  );

  // Cross-feature: the same UI build opens the history of the renamed session.
  await page.getByTestId("session-card").click();
  const history = page.getByTestId("history-panel");
  await expect(history).toBeVisible();
  await expect(
    history.getByRole("heading", { name: "我的端到端会话" }),
  ).toBeVisible();
  await history.getByRole("button", { name: "关闭对话历史" }).click();
  await expect(history).toHaveCount(0);

  // Favorite shows its current state and pins the card.
  const favorite = page.getByTestId("favorite-toggle");
  await expect(favorite).toHaveAttribute("aria-pressed", "false");
  await favorite.click();
  await expect(favorite).toHaveAttribute("aria-pressed", "true");
  await expect(favorite).toContainText("已收藏");
  await expect(page.getByTestId("pinned-badge")).toBeVisible();

  // A reload proves the server owns the attributes, not React state.
  await page.reload();
  await expect(page.getByTestId("session-title")).toHaveText(
    "我的端到端会话",
  );
  await expect(page.getByTestId("favorite-toggle")).toHaveAttribute(
    "aria-pressed",
    "true",
  );

  // Hide removes the card from the visible list; the hidden view restores it.
  await page.getByTestId("hide-toggle").click();
  await expect(page.getByTestId("session-card")).toHaveCount(0);
  await page.getByTestId("hidden-nav").click();
  await expect(page.getByTestId("session-card")).toHaveCount(1);
  await expect(page.getByTestId("hide-toggle")).toContainText("恢复");
  await page.getByTestId("hide-toggle").click();
  await expect(page.getByTestId("session-card")).toHaveCount(0);
  await expect(page.getByTestId("empty-state")).toBeVisible();

  await page.getByRole("button", { name: "全部会话" }).click();
  await expect(page.getByTestId("session-card")).toHaveCount(1);

  const response = await page.request.get(url + "/api/sessions");
  expect(response.status()).toBe(200);
  const body = (await response.json()) as {
    sessions: Array<Record<string, unknown>>;
  };
  expect(body.sessions[0].title).toBe("我的端到端会话");
  expect(body.sessions[0].favorite).toBe(true);
  expect(body.sessions[0].hidden).toBe(false);

  // Management operations never touch the native transcript.
  expect(hash(transcript)).toBe(beforeHash);
});

test("网页只读查看原生终端：输入无效、断线不终止、重连补显", async ({ page }) => {
  await page.goto(url);

  // The running worker is discovered from /api/status, so a reload does not
  // start a second terminal.
  await expect(page.getByTestId("open-terminal")).toBeVisible();
  await page.getByTestId("open-terminal").click();

  const panel = page.getByTestId("terminal-dialog");
  const terminal = page.locator(".xterm-rows");
  await expect(panel).toBeVisible();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接 · 只读");
  await expect(terminal).toContainText("FAKE-READY", { timeout: 20000 });
  await expect(page.getByTestId("terminal-note")).toContainText("1 MiB");
  await expect(page.getByTestId("terminal-note")).toContainText("不是完整屏幕快照");

  // Ticket #10: input stays off by default; the explicit switch is present and
  // unchecked until the user turns it on.
  await expect(page.getByTestId("input-toggle")).toHaveAttribute(
    "aria-checked",
    "false",
  );

  // UI-level negative: typing in a read-only terminal never reaches the PTY.
  await page.locator(".terminal-host").click();
  await page.keyboard.type("browser-proof");
  await page.keyboard.press("Enter");
  await page.waitForTimeout(800);
  await expect(terminal).not.toContainText("ECHO:browser-proof");
  expect(readNativeLog()).not.toContain("ECHO:browser-proof");

  // Protocol-level negative: a raw WebSocket also cannot write while read-only.
  await page.evaluate(async (launch) => {
    await new Promise<void>((resolve) => {
      const scheme = location.protocol === "https:" ? "wss" : "ws";
      const ws = new WebSocket(
        `${scheme}://${location.host}/api/launches/${launch}/terminal`,
      );
      ws.onopen = () => {
        ws.send(new TextEncoder().encode("browser-proof\r"));
        ws.send(JSON.stringify({ type: "input", data: btoa("browser-proof\r") }));
        window.setTimeout(() => {
          ws.close();
          resolve();
        }, 400);
      };
      ws.onerror = () => resolve();
    });
  }, launchID);
  await page.waitForTimeout(800);
  await expect(terminal).not.toContainText("ECHO:browser-proof");
  expect(readNativeLog()).not.toContain("ECHO:browser-proof");

  // Native input reaches the one shared PTY and both views see the same bytes.
  worker!.stdin!.write("native-proof\r");
  await expect(terminal).toContainText("ECHO:native-proof");
  await expect.poll(readNativeLog).toContain("ECHO:native-proof");

  // Closing the browser page/view must not stop the native Agent.
  await page.getByTestId("close-terminal").click();
  await expect(panel).toHaveCount(0);
  worker!.stdin!.write("after-close\r");
  await expect.poll(readNativeLog).toContain("ECHO:after-close");
  const statusResponse = await page.request.get(url + "/api/status");
  const statusBody = (await statusResponse.json()) as {
    launches: Array<{ id: string; status: string }>;
  };
  expect(statusBody.launches.find((item) => item.id === launchID)?.status).toBe(
    "running",
  );

  // Reopening replays output produced while no browser was attached.
  await page.reload();
  await expect(page.getByTestId("open-terminal")).toBeVisible();
  await page.getByTestId("open-terminal").click();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接 · 只读");
  await expect(page.locator(".xterm-rows")).toContainText("ECHO:native-proof");
  await expect(page.locator(".xterm-rows")).toContainText("ECHO:after-close");
  await expect(page.getByTestId("terminal-replay")).toContainText(
    "不是完整屏幕快照",
  );

  // The native transcript stayed byte-identical throughout.
  expect(hash(transcript)).toBe(beforeHash);
});

test("损坏记录显示可忽略的扫描提示且不隐藏会话列表", async ({ page }) => {
  const brokenID = "87654321-4321-4321-8321-cba987654321";
  const broken = path.join(sessionDir, "broken-e2e.jsonl");
  writeFileSync(
    broken,
    JSON.stringify({
      type: "session_meta",
      payload: { id: brokenID, cwd },
    }) +
      "\nnot json at all\n",
  );

  await page.goto(url);
  await page.getByRole("button", { name: "刷新会话" }).click();

  const banner = page.getByTestId("scan-warnings");
  await expect(banner).toBeVisible();
  await expect(banner).toContainText("扫描提示");
  await expect(banner).toContainText("损坏");
  // The warning is additive: the readable session list stays on screen.
  await expect(page.getByTestId("session-card").first()).toBeVisible();

  // Dismissing collapses the current warning set without touching the list.
  await banner.getByRole("button", { name: "忽略扫描提示" }).click();
  await expect(banner).toHaveCount(0);
  await expect(page.getByTestId("session-card").first()).toBeVisible();

  // Clean up the synthetic bad file; the native tree is left as it was.
  rmSync(broken, { force: true });
  await page.getByRole("button", { name: "刷新会话" }).click();
  await expect(page.getByTestId("scan-warnings")).toHaveCount(0);
});
