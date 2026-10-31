import { test, expect } from "@playwright/test";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { createHash } from "node:crypto";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import os from "node:os";
import path from "node:path";

// Ticket #12: repeated opens must not start a second worker, and a launch whose
// worker disappeared is reported as unknown until the user confirms the
// original terminal is gone. The fake Agent is a Node script; no real Codex or
// Claude install, login or model call is involved.
const base = path.resolve("..");
const binary = path.join(
  base,
  "work",
  process.platform === "win32" ? "agentrepo-e2e.exe" : "agentrepo-e2e",
);
const nativeID = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa";
const staleID = "cccccccccccccccccccccccccccccccc";

let server: ChildProcess | undefined;
let root = "";
let data = "";
let codex = "";
let cwd = "";
let url = "";
let key = "";

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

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

async function launchesForKey(): Promise<LaunchRecord[]> {
  return (await launches()).filter((launch) => launch.key === key);
}

async function waitForStatus(
  matches: (launch: LaunchRecord) => boolean,
  label: string,
): Promise<LaunchRecord> {
  for (let i = 0; i < 300; i++) {
    const found = (await launchesForKey()).find(matches);
    if (found) return found;
    await sleep(100);
  }
  throw new Error("launch never " + label + ": " + JSON.stringify(await launchesForKey()));
}

// activeLaunches blocks until no managed terminal for this session is opening
// or running, so the next case starts from a terminal registry.
async function waitUntilIdle(): Promise<void> {
  for (let i = 0; i < 400; i++) {
    const active = (await launchesForKey()).some(
      (launch) => launch.status === "opening" || launch.status === "running",
    );
    if (!active) {
      // The worker writes "exited" just before it releases the session lock;
      // give the deferred unlock a moment so the next open is not refused with
      // the "terminal still running" message.
      await sleep(300);
      const stillActive = (await launchesForKey()).some(
        (launch) => launch.status === "opening" || launch.status === "running",
      );
      if (!stillActive) return;
      continue;
    }
    await sleep(100);
  }
  throw new Error("launch never finished: " + JSON.stringify(await launchesForKey()));
}

test.beforeAll(async () => {
  mkdirSync(path.join(base, "work"), { recursive: true });
  execFileSync("go", ["build", "-o", binary, "./cmd/agentrepo"], {
    cwd: base,
    stdio: "inherit",
  });

  root = mkdtempSync(path.join(os.tmpdir(), "agentrepo-locks-"));
  codex = path.join(root, "codex");
  const claude = path.join(root, "claude");
  data = path.join(root, "data");
  cwd = path.join(root, "锁测试工作区");
  const sessionDir = path.join(codex, "sessions", "2026", "10", "31");
  for (const dir of [sessionDir, claude, data, cwd]) {
    mkdirSync(dir, { recursive: true });
  }
  writeFileSync(
    path.join(sessionDir, "rollout-locks.jsonl"),
    [
      JSON.stringify({ type: "session_meta", payload: { id: nativeID, cwd } }),
      JSON.stringify({
        type: "response_item",
        timestamp: "2026-10-31T10:00:00Z",
        payload: {
          type: "message",
          role: "user",
          content: [{ type: "input_text", text: "互斥测试会话" }],
        },
      }),
    ].join("\n") + "\n",
  );

  // Stay alive long enough for the UI/status poll to observe running, then exit
  // on its own so no worker is left behind.
  const fake = path.join(root, "slow-agent.cjs");
  writeFileSync(fake, 'console.log("LOCK_AGENT_READY");\nsetTimeout(() => process.exit(0), 8000);\n');

  key = createHash("sha256").update("codex:" + nativeID).digest("hex").slice(0, 32);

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
  try {
    await waitUntilIdle();
  } catch {
    // The server may already be gone; nothing to wait for.
  }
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

test("双击继续会话只产生一个启动记录，随后运行中展示查看终端", async ({ page }) => {
  await page.goto(url);
  const continueButton = page.getByTestId("continue-session");
  await expect(continueButton).toBeEnabled();

  // The scope caveat is stated in the UI, not only in docs.
  await expect(page.getByTestId("terminal-scope-note")).toContainText(
    "不在互斥保护范围内",
  );

  await continueButton.dblclick();

  await expect(page.getByTestId("launch-status")).toHaveText(
    /正在打开原生终端|原生终端运行中/,
    { timeout: 20000 },
  );
  const running = await waitForStatus(
    (launch) => launch.status === "running",
    "reached running",
  );
  const records = await launchesForKey();
  expect(records).toHaveLength(1);
  expect(records[0].id).toBe(running.id);

  // A running launch disables the open button and offers the live terminal.
  await expect(continueButton).toBeDisabled();
  await expect(page.getByTestId("open-terminal")).toBeVisible();

  // The second click must not have started another worker at the API level.
  await expect
    .poll(async () => (await launchesForKey()).length, { timeout: 5000 })
    .toBe(1);

  await waitUntilIdle();
});

test("并发两次打开只有一次成功，落败方拿到同一 launchId", async ({ request }) => {
  await waitUntilIdle();
  const [first, second] = await Promise.all([
    request.post(url + "/api/sessions/" + key + "/open", { data: {} }),
    request.post(url + "/api/sessions/" + key + "/open", { data: {} }),
  ]);
  const statuses = [first.status(), second.status()].sort();
  expect(statuses).toEqual([200, 409]);

  const winner = first.status() === 200 ? first : second;
  const loser = first.status() === 409 ? first : second;
  const winnerBody = (await winner.json()) as LaunchRecord;
  const loserBody = (await loser.json()) as { error: string; launchId: string; status: string };
  expect(loserBody.launchId).toBe(winnerBody.id);
  expect(loserBody.status).toBe("opening");
  expect(loserBody.error).toContain("已在");

  // Exactly one active launch exists for the session (older exhausted records
  // stay as history).
  await expect
    .poll(
      async () =>
        (await launchesForKey()).filter(
          (launch) => launch.status === "opening" || launch.status === "running",
        ).length,
      { timeout: 5000 },
    )
    .toBe(1);
  await waitUntilIdle();
});

test("Worker 消失后显示 unknown，确认后才可再次打开", async ({ page }) => {
  await waitUntilIdle();

  // Simulate a worker that died without writing an exit state: the last state
  // says running, but no process holds the session lock.
  const created = new Date().toISOString();
  const spec = path.join(data, "launches", staleID + ".json");
  mkdirSync(path.dirname(spec), { recursive: true });
  writeFileSync(
    spec,
    JSON.stringify({
      id: staleID,
      key,
      agent: "codex",
      sessionId: nativeID,
      cwd,
      home: codex,
      executable: process.execPath,
      args: [],
      writable: false,
      created,
    }),
  );
  writeFileSync(
    path.join(data, "launches", staleID + ".state"),
    JSON.stringify({
      id: staleID,
      key,
      agent: "codex",
      cwd,
      status: "running",
      created,
      updated: created,
    }),
  );

  await page.goto(url);
  const status = page.getByTestId("launch-status");
  await expect(status).toContainText("状态未知", { timeout: 15000 });
  await expect(page.getByTestId("continue-session")).toBeDisabled();
  const acknowledge = page.getByTestId("acknowledge-launch");
  await expect(acknowledge).toBeVisible();
  await expect(page.getByTestId("unknown-hint")).toContainText("解除不会结束任何进程");

  const unknown = (await launchesForKey()).find((launch) => launch.id === staleID);
  expect(unknown?.status).toBe("unknown");

  await acknowledge.click();
  await expect(status).toHaveText("原生终端已退出", { timeout: 15000 });
  await expect(page.getByTestId("continue-session")).toBeEnabled();

  // After confirming, the same session opens again with a fresh launch ID.
  await page.getByTestId("continue-session").click();
  await expect(status).toHaveText(/正在打开原生终端|原生终端运行中/, {
    timeout: 20000,
  });
  const reopened = await waitForStatus(
    (launch) => launch.status === "running" && launch.id !== staleID,
    "reopened after acknowledge",
  );
  expect(reopened.id).not.toBe(staleID);
  await waitUntilIdle();
});

test("数据目录锁拒绝第二个服务，重启后保留启动登记", async () => {
  // The running service owns <data-dir>/server.lock for its whole lifetime.
  const second = spawn(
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
      path.join(root, "claude"),
    ],
    { windowsHide: true, stdio: ["ignore", "pipe", "pipe"] },
  );
  let output = "";
  second.stderr!.on("data", (chunk) => (output += chunk.toString()));
  second.stdout!.on("data", (chunk) => (output += chunk.toString()));
  const code = await new Promise<number>((resolve) => {
    second.once("exit", (exit) => resolve(exit ?? -1));
    setTimeout(() => {
      second.kill();
      resolve(-1);
    }, 15000);
  });
  expect(code).not.toBe(0);
  expect(output).toContain("数据目录");
  expect(output).toContain("另一个 AgentRepo");

  // The surviving service still serves the persisted launch registry.
  expect((await launches()).length).toBeGreaterThan(0);
  if (!existsSync(path.join(data, "launches", staleID + ".state"))) {
    throw new Error("acknowledged launch record disappeared");
  }
  const acknowledged = JSON.parse(
    readFileSync(path.join(data, "launches", staleID + ".state"), "utf8"),
  ) as { status: string };
  expect(acknowledged.status).toBe("exited");
});
