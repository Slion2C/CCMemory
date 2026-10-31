import { test, expect } from "@playwright/test";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";

const base = path.resolve("..");
const binary = path.join(
  base,
  "work",
  process.platform === "win32" ? "agentrepo-e2e.exe" : "agentrepo-e2e",
);
const nativeID = "12345678-1234-4234-8234-123456789abc";

let server: ChildProcess | undefined;
let root = "";
let cwd = "";
let transcript = "";
let beforeHash = "";
let url = "";

const hash = (file: string) =>
  createHash("sha256").update(readFileSync(file)).digest("hex");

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
  const sessionDir = path.join(codex, "sessions", "2026", "10", "31");
  mkdirSync(sessionDir, { recursive: true });
  mkdirSync(cwd, { recursive: true });
  mkdirSync(claude, { recursive: true });

  transcript = path.join(sessionDir, "rollout-e2e.jsonl");
  const records = [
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
  writeFileSync(
    transcript,
    records.map((record) => JSON.stringify(record)).join("\n") + "\n",
  );
  writeFileSync(
    path.join(codex, "session_index.jsonl"),
    JSON.stringify({ id: nativeID, thread_name: "原生标题（端到端）" }) + "\n",
  );
  beforeHash = hash(transcript);

  server = spawn(
    binary,
    [
      "--port",
      "0",
      "--data-dir",
      data,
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
      return;
    }
    if (server.exitCode !== null) {
      throw new Error("AgentRepo exited before listening:\n" + logs);
    }
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  throw new Error("AgentRepo did not start:\n" + logs);
});

test.afterAll(async () => {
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
