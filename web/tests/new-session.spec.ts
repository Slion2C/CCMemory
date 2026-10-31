import { test, expect } from "@playwright/test";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";

// This spec covers ticket #11: a brand-new session must go through the same
// worker/PTY launch path as "继续会话", reach the running state, and report
// readable errors for a bad working directory.
const base = path.resolve("..");
const binary = path.join(
  base,
  "work",
  process.platform === "win32" ? "agentrepo-e2e.exe" : "agentrepo-e2e",
);

let server: ChildProcess | undefined;
let root = "";
let cwd = "";
let url = "";

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

// The fake Agent is a tiny Node script, so no real Codex/Claude install, login
// or model call is involved. It stays alive long enough for the UI's status
// poll to observe "running", then exits on its own.
const fakeAgent = `console.log("FAKE_AGENT_READY " + process.cwd());
setTimeout(() => process.exit(0), 12000);
`;

async function waitForLaunchesToFinish(): Promise<void> {
  for (let i = 0; i < 300; i++) {
    try {
      const response = await fetch(url + "/api/status");
      const body = (await response.json()) as {
        launches?: Array<{ status?: string }>;
      };
      const active = (body.launches ?? []).some(
        (launch) => launch.status === "opening" || launch.status === "running",
      );
      if (!active) return;
    } catch {
      // The server may already be gone; nothing to wait for.
      return;
    }
    await sleep(100);
  }
}

test.beforeAll(async () => {
  mkdirSync(path.join(base, "work"), { recursive: true });
  execFileSync("go", ["build", "-o", binary, "./cmd/agentrepo"], {
    cwd: base,
    stdio: "inherit",
  });

  root = mkdtempSync(path.join(os.tmpdir(), "agentrepo-new-"));
  const codex = path.join(root, "codex");
  const claude = path.join(root, "claude");
  const data = path.join(root, "data");
  cwd = path.join(root, "临时工作区");
  for (const dir of [codex, claude, data, cwd]) {
    mkdirSync(dir, { recursive: true });
  }
  const fake = path.join(root, "fake-agent.cjs");
  writeFileSync(fake, fakeAgent);

  // --codex-bin / --claude-bin are the ticket-#8 resolution seam: the worker
  // executes this script through Node instead of a real Agent CLI.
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
      "--codex-bin",
      fake,
      "--claude-bin",
      fake,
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
    await sleep(100);
  }
  throw new Error("AgentRepo did not start:\n" + logs);
});

test.afterAll(async () => {
  // The worker owns its native process and does not stop with the service, so
  // wait for the fake Agent to exit before removing its working directory.
  await waitForLaunchesToFinish();
  if (server && server.exitCode === null) {
    server.kill();
    await new Promise((resolve) => server!.once("exit", resolve));
  }
  if (root) {
    for (let attempt = 0; attempt < 10; attempt++) {
      try {
        rmSync(root, { recursive: true, force: true });
        return;
      } catch {
        await sleep(200);
      }
    }
  }
});

test("新建会话在临时目录启动假 Agent 并进入运行中", async ({ page, request }) => {
  await page.goto(url);
  await page.getByTestId("new-session-open").click();

  const dialog = page.getByTestId("new-session-dialog");
  await expect(dialog).toBeVisible();
  await expect(dialog.getByRole("heading", { name: "新建会话" })).toBeVisible();
  // The login hint is stated before launching, not only after a failure.
  await expect(page.getByTestId("login-hint")).toContainText("原生终端窗口");

  await page.getByTestId("new-session-agent").selectOption("codex");
  await page.getByTestId("new-session-cwd").fill(cwd);
  await page.getByTestId("new-session-submit").click();

  const status = page.getByTestId("new-session-status");
  await expect(status).toHaveText(/正在打开原生终端|原生终端运行中/, {
    timeout: 15000,
  });
  await expect(status).toHaveText("原生终端运行中", { timeout: 20000 });

  // The UI states where the session will appear and that login stays native.
  await expect(page.getByTestId("catalog-pending")).toContainText(
    "暂时不会出现在目录中",
  );
  await expect(page.getByTestId("login-hint")).toContainText("不会检测登录状态");

  const statusResponse = await request.get(url + "/api/status");
  expect(statusResponse.status()).toBe(200);
  const statusBody = (await statusResponse.json()) as {
    launches: Array<Record<string, unknown>>;
  };
  const launch = statusBody.launches.find((item) => item.cwd === cwd);
  expect(launch).toBeTruthy();
  expect(launch!.agent).toBe("codex");
  expect(launch!.status).toBe("running");
  // No native ID exists yet: the key is derived from (agent, normalized cwd).
  expect(launch!.key).toMatch(/^new-codex-[0-9a-f]{16}$/);

  // A new session is not a fake catalog row; only the Agent's own transcript
  // will make it appear after a refresh.
  const sessionsResponse = await request.get(url + "/api/sessions");
  const sessionsBody = (await sessionsResponse.json()) as {
    sessions: unknown[];
  };
  expect(sessionsBody.sessions).toHaveLength(0);
});

test("无效目录返回可读错误且不启动终端", async ({ page, request }) => {
  await page.goto(url);
  await page.getByTestId("new-session-open").click();

  const missing = path.join(root, "不存在的目录");
  await page.getByTestId("new-session-cwd").fill(missing);
  await page.getByTestId("new-session-submit").click();

  const error = page.getByTestId("new-session-error");
  await expect(error).toBeVisible();
  await expect(error).toContainText("工作目录不存在");
  await expect(page.getByTestId("new-session-status")).toHaveCount(0);

  // The same rejection is stable at the API layer: relative paths are a 400
  // request error and never create a launch record.
  const relative = await request.post(url + "/api/new", {
    data: { agent: "codex", cwd: "relative-work" },
  });
  expect(relative.status()).toBe(400);
  const failure = (await relative.json()) as { error: string };
  expect(failure.error).toContain("绝对路径");

  const after = await request.get(url + "/api/status");
  const afterBody = (await after.json()) as {
    launches: Array<{ cwd: string }>;
  };
  expect(afterBody.launches.some((item) => item.cwd === missing)).toBe(false);
  expect(afterBody.launches.some((item) => item.cwd === "relative-work")).toBe(
    false,
  );
});
