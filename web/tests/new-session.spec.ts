import { test, expect } from "@playwright/test";
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, writeFileSync } from "node:fs";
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

// This spec covers ticket #11: a brand-new session must go through the same
// worker/PTY launch path as "继续会话", reach the running state, report readable
// errors for a bad working directory, and be viewable and operable in the web
// terminal before any catalog row exists.
let server: ServerHandle | undefined;
let workspace: Workspace;
let cwd = "";
let terminalCWD = "";
let listCWD = "";
let wtRepo = "";
let url = "";

// Runs one real Git command for the worktree-mode test.
function git(dir: string, ...args: string[]): string {
  return execFileSync("git", args, {
    cwd: dir,
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"],
    env: { ...process.env, GIT_CONFIG_NOSYSTEM: "1", GIT_TERMINAL_PROMPT: "0" },
  }).trim();
}

// The fake Agent is a tiny Node script, so no real Codex/Claude install, login
// or model call is involved. It prints a ready marker and echoes lines, so the
// browser terminal can be proven to reach the same PTY the worker owns. It
// exits on its own after 20s so the spec leaves no worker behind.
const fakeAgent = `
const out = (line) => process.stdout.write(line + "\\r\\n");
out("FAKE_AGENT_READY " + process.cwd());
require("node:readline").createInterface({ input: process.stdin })
  .on("line", (s) => {
    if (s.trim() === "quit") process.exit(0);
    out("ECHO:" + s.trim());
  });
setTimeout(() => process.exit(0), 20000);
`;

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-new-");
  cwd = path.join(workspace.root, "临时工作区");
  terminalCWD = path.join(workspace.root, "终端工作区");
  listCWD = path.join(workspace.root, "列表工作区");
  // A real repository keeps the worktree-mode test on the production path: the
  // server creates a linked worktree with the Git CLI and launches in it.
  wtRepo = path.join(workspace.root, "工作树仓库");
  mkdirSync(wtRepo, { recursive: true });
  git(wtRepo, "init", "-b", "main");
  git(wtRepo, "config", "user.email", "agentrepo@example.invalid");
  git(wtRepo, "config", "user.name", "AgentRepo Test");
  git(wtRepo, "config", "commit.gpgsign", "false");
  writeFileSync(path.join(wtRepo, "a.txt"), "one\n");
  git(wtRepo, "add", "--", "a.txt");
  git(wtRepo, "commit", "-m", "chore: first");
  // No transcript is written for this repository: this spec asserts that a new
  // launch creates no catalog row, so discovery must stay empty. The worktree
  // mode takes the repository path directly from the input.
  for (const dir of [cwd, terminalCWD, listCWD]) {
    mkdirSync(dir, { recursive: true });
  }
  const fake = path.join(workspace.root, "fake-agent.cjs");
  writeFileSync(fake, fakeAgent);

  // --codex-bin / --claude-bin are the ticket-#8 resolution seam: the worker
  // executes this script through Node instead of a real Agent CLI.
  server = await startServer({
    workspace,
    args: ["--codex-bin", fake, "--claude-bin", fake],
  });
  url = server.url;
});

test.afterAll(async () => {
  // The worker owns its native process and does not stop with the service, so
  // wait for the fake Agent to exit before removing its working directory.
  if (server) await waitForLaunchesToFinish(server.url);
  await stopServer(server);
  removeWorkspace(workspace);
});

test("工作目录可通过本机系统目录选择器填写", async ({ page }) => {
  await page.route("**/api/pick-directory", async (route) => {
    if (route.request().method() === "POST") {
      await route.fulfill({ json: { id: "pick-ok", status: "pending" } });
      return;
    }
    await route.fallback();
  });
  await page.route("**/api/pick-directory/pick-ok", (route) =>
    route.fulfill({ json: { status: "selected", path: cwd } }),
  );

  await page.goto(url);
  await page.getByTestId("new-session-open").click();
  await expect(page.getByTestId("new-session-dialog")).toBeVisible();
  await page.getByTestId("new-session-browse").click();
  await expect(page.getByTestId("new-session-cwd")).toHaveValue(cwd);
  await expect(page.getByTestId("new-session-browse")).toBeEnabled();
});

test("取消或失败时保留手填路径并提示原因", async ({ page }) => {
  let status = "canceled";
  await page.route("**/api/pick-directory", (route) =>
    route.request().method() === "POST"
      ? route.fulfill({ json: { id: "pick-cancel", status: "pending" } })
      : route.fallback(),
  );
  await page.route("**/api/pick-directory/pick-cancel", (route) =>
    route.fulfill({ json: { status } }),
  );

  await page.goto(url);
  await page.getByTestId("new-session-open").click();
  await page.getByTestId("new-session-cwd").fill(cwd);
  await page.getByTestId("new-session-browse").click();
  await expect(page.getByTestId("new-session-cwd")).toHaveValue(cwd);
  await expect(page.getByTestId("new-session-error")).toHaveCount(0);

  status = "failed";
  await page.getByTestId("new-session-browse").click();
  await expect(page.getByTestId("new-session-error")).toContainText(
    "无法打开目录选择器",
  );
  await expect(page.getByTestId("new-session-cwd")).toHaveValue(cwd);
});

test("新建会话弹窗层级高于顶栏，背景工作区 inert", async ({ page }) => {
  // 720p and 390px both place the fixed dialog under the 48px topbar band; the
  // dialog must still win hit-testing there and the shell must be inert.
  for (const size of [
    { width: 1280, height: 720 },
    { width: 390, height: 844 },
  ]) {
    await page.setViewportSize(size);
    await page.goto(url);
    await page.getByTestId("new-session-open").click();
    const dialog = page.getByTestId("new-session-dialog");
    await expect(dialog).toBeVisible();

    const layers = await page.evaluate(() => {
      const z = (selector: string) => {
        const element = document.querySelector(selector);
        return element ? Number(getComputedStyle(element).zIndex) || 0 : 0;
      };
      return {
        topbar: z(".app-topbar"),
        backdrop: z(".new-session-backdrop"),
        dialog: z(".new-session-dialog"),
      };
    });
    expect(layers.topbar).toBeGreaterThan(0);
    expect(layers.backdrop).toBeGreaterThan(layers.topbar);
    expect(layers.dialog).toBeGreaterThan(layers.topbar);

    const dialogBox = (await dialog.boundingBox())!;
    // <=760px must keep the media-query `width: auto`, i.e. the 12px inset
    // on each side; a late fixed-width rule used to override that to 100%-32px.
    if (size.width <= 760) {
      expect(dialogBox.width).toBeGreaterThanOrEqual(size.width - 26);
    }
    const topbarBox = (await page.locator(".app-topbar").boundingBox())!;
    const overlapTop = Math.max(dialogBox.y, topbarBox.y);
    const overlapBottom = Math.min(
      dialogBox.y + dialogBox.height,
      topbarBox.y + topbarBox.height,
    );
    expect(overlapBottom).toBeGreaterThan(overlapTop);
    const hit = await page.evaluate(
      ({ x, y }) => {
        const element = document.elementFromPoint(x, y);
        return Boolean(element?.closest('[data-testid="new-session-dialog"]'));
      },
      {
        x: dialogBox.x + dialogBox.width / 2,
        y: (overlapTop + overlapBottom) / 2,
      },
    );
    expect(hit).toBe(true);

    await expect(page.locator(".app-frame")).toHaveAttribute("inert", "");
    await dialog.locator(".new-session-head button").last().click();
    await expect(dialog).toHaveCount(0);
    await expect(page.locator(".app-frame")).not.toHaveAttribute("inert", "");
  }
});

test("新建会话在临时目录启动假 Agent 并进入运行中", async ({
  page,
  request,
}) => {
  await page.goto(url);
  await page.getByTestId("new-session-open").click();

  const dialog = page.getByTestId("new-session-dialog");
  await expect(dialog).toBeVisible();
  await expect(dialog.getByRole("heading", { name: "新建会话" })).toBeVisible();

  await page.getByTestId("new-session-agent").selectOption("codex");
  await page.getByTestId("new-session-cwd").fill(cwd);
  await page.getByTestId("new-session-submit").click();

  const status = page.getByTestId("new-session-status");
  await expect(status).toHaveText(/正在启动终端|终端运行中/, {
    timeout: 15000,
  });
  await expect(status).toHaveText("终端运行中", { timeout: 20000 });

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

  const missing = path.join(workspace.root, "不存在的目录");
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

test("新建会话的网页终端立即可达，并能操作同一个 PTY", async ({ page }) => {
  await page.goto(url);
  await page.getByTestId("new-session-open").click();
  await page.getByTestId("new-session-cwd").fill(terminalCWD);
  await page.getByTestId("new-session-submit").click();
  await expect(page.getByTestId("new-session-status")).toHaveText(
    "终端运行中",
    {
      timeout: 20000,
    },
  );

  // The dialog offers the live browser terminal as soon as the launch exists;
  // it opens in the right-hand panel, not in a modal overlay.
  const viewTerminal = page.getByTestId("new-session-terminal");
  await expect(viewTerminal).toBeVisible();
  await viewTerminal.click();

  const panel = page.getByTestId("session-panel");
  await expect(panel).toBeVisible();
  await expect(panel.getByTestId("panel-terminal")).toBeVisible();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接");
  await expect(page.locator(".xterm-rows")).toContainText("FAKE_AGENT_READY", {
    timeout: 20000,
  });

  // Operating the new session from the web proves the browser shares the
  // worker's PTY: the fake Agent echoes whatever the browser sends.
  await page.getByTestId("input-toggle").click();
  await expect(page.getByTestId("input-toggle")).toHaveAttribute(
    "aria-checked",
    "true",
  );
  await page.locator(".terminal-host").click();
  await page.keyboard.type("web-new-session\r");
  await expect(page.locator(".xterm-rows")).toContainText(
    "ECHO:web-new-session",
    { timeout: 15000 },
  );

  await page.getByTestId("panel-close").click();
  await expect(page.getByTestId("session-panel")).toHaveCount(0);
});

test("关闭新建会话对话框后可从最近终端列表重新打开终端", async ({ page }) => {
  await page.goto(url);
  await page.getByTestId("new-session-open").click();
  await page.getByTestId("new-session-cwd").fill(listCWD);
  await page.getByTestId("new-session-submit").click();
  await expect(page.getByTestId("new-session-status")).toHaveText(
    "终端运行中",
    {
      timeout: 20000,
    },
  );

  await page
    .getByTestId("new-session-dialog")
    .getByRole("button", { name: "关闭", exact: true })
    .click();
  await expect(page.getByTestId("new-session-dialog")).toHaveCount(0);

  // The new session has no catalog row yet, so /api/status is what keeps its
  // live terminal reachable after the dialog is gone.
  const item = page.getByTestId("launch-item").filter({
    has: page.getByRole("button", {
      name: `在面板中查看终端：${listCWD}`,
      exact: true,
    }),
  });
  await expect(item).toBeVisible({ timeout: 10000 });
  await expect(item.getByTestId("launch-item-status")).toContainText("运行中");
  await item.getByTestId("launch-terminal").click();

  await expect(page.getByTestId("session-panel")).toBeVisible();
  await expect(page.getByTestId("terminal-status")).toContainText("已连接");
  await expect(page.locator(".xterm-rows")).toContainText("FAKE_AGENT_READY", {
    timeout: 20000,
  });
});

test("新建会话可直接创建真实 Git 工作树并在其中启动终端", async ({ page, request }) => {
  await page.goto(url);
  await page.getByTestId("new-session-open").click();
  const dialog = page.getByTestId("new-session-dialog");
  await expect(dialog).toBeVisible();

  // The default remains the existing-directory form; the worktree mode is an
  // explicit switch.
  await expect(page.getByTestId("new-session-mode-existing")).toHaveAttribute("aria-pressed", "true");
  await page.getByTestId("new-session-mode-worktree").click();
  await expect(page.getByTestId("new-session-mode-worktree")).toHaveAttribute("aria-pressed", "true");

  await page.getByTestId("new-session-base-repo").fill(wtRepo);
  await expect(page.getByTestId("new-session-base-summary")).toContainText("工作树仓库");
  await page.getByTestId("new-session-branch").fill("wt/e2e-session");

  const expected = path.join(
    path.dirname(wtRepo),
    path.basename(wtRepo) + "-worktrees",
    "wt-e2e-session",
  );
  await expect(page.getByTestId("new-session-wt-path")).toHaveValue(expected);

  await page.getByTestId("new-session-submit").click();
  await expect(page.getByTestId("new-session-status")).toHaveText("终端运行中", {
    timeout: 20000,
  });

  // The worktree is real: the committed file is checked out and the launch runs
  // in that directory rather than in the base repository.
  expect(existsSync(path.join(expected, "a.txt"))).toBe(true);
  const status = (await (await request.get(url + "/api/status")).json()) as {
    launches: Array<{ cwd: string; status: string; agent: string }>;
  };
  const launch = status.launches.find((item) => path.normalize(item.cwd) === path.normalize(expected));
  expect(launch).toBeTruthy();
  expect(launch!.status).toBe("running");
  expect(launch!.agent).toBe("codex");

  // The main worktree is untouched: its HEAD is still on main.
  expect(git(wtRepo, "rev-parse", "--abbrev-ref", "HEAD")).toBe("main");
  expect(git(wtRepo, "rev-parse", "--abbrev-ref", "wt/e2e-session")).toBe("wt/e2e-session");

  await dialog.getByRole("button", { name: "关闭", exact: true }).click();
  await expect(dialog).toHaveCount(0);
});
