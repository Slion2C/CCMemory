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
  writeCodexTranscript,
  type ServerHandle,
  type Workspace,
} from "./helpers";

// Real Local worktrees: every assertion below is backed by the actual Git CLI
// and real directories, because the panel is a management surface, not a sample.

let workspace: Workspace;
let server: ServerHandle | undefined;
let repo = "";

function git(dir: string, ...args: string[]): string {
  return execFileSync("git", args, {
    cwd: dir,
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"],
    env: { ...process.env, GIT_CONFIG_NOSYSTEM: "1", GIT_TERMINAL_PROMPT: "0" },
  }).trim();
}

/** Commit one file and return the new HEAD. */
function commit(dir: string, name: string, text: string, message: string): string {
  writeFileSync(path.join(dir, name), text);
  git(dir, "add", "--", name);
  git(dir, "commit", "-m", message);
  return git(dir, "rev-parse", "HEAD");
}

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-worktree-");
  repo = path.join(workspace.root, "demo");
  mkdirSync(repo, { recursive: true });
  git(repo, "init", "-b", "main");
  git(repo, "config", "user.email", "agentrepo@example.invalid");
  git(repo, "config", "user.name", "AgentRepo Test");
  git(repo, "config", "commit.gpgsign", "false");
  commit(repo, "a.txt", "one\n", "chore: first");
  git(repo, "checkout", "-b", "feat/topic");
  commit(repo, "b.txt", "two\n", "feat: topic");
  git(repo, "checkout", "main");
  commit(repo, "c.txt", "three\n", "feat: main work");
  // A real two-parent merge is what proves the graph reads Git's own topology.
  git(repo, "merge", "--no-ff", "-m", "merge: topic", "feat/topic");

  // The sidebar offers repositories discovered from sessions, so one native
  // transcript must point into this repository.
  writeCodexTranscript(path.join(workspace.codexHome, "sessions", "rollout-worktree.jsonl"), [
    {
      type: "session_meta",
      payload: { id: "22222222-2222-4222-8222-222222222222", cwd: repo },
    },
    {
      type: "response_item",
      timestamp: "2026-11-01T10:00:00Z",
      payload: { type: "message", role: "user", content: [{ type: "input_text", text: "整理工作树" }] },
    },
  ]);
  server = await startServer({ workspace });
});

test.afterAll(async () => {
  await stopServer(server);
  removeWorkspace(workspace);
});

/** Opens the worktree lane and returns the canonical repository path the server
 * reports, so later assertions never depend on drive-letter casing. */
async function openWorktreeLane(page: import("@playwright/test").Page): Promise<string> {
  await page.goto(server!.url);
  await page.getByRole("button", { name: "工作树", exact: true }).click();
  await expect(page.getByTestId("wt-panel")).toBeVisible();
  const select = page.getByTestId("wt-repo-select");
  await expect(select).toHaveValue(/demo$/i);
  return (await select.inputValue()).replaceAll("/", path.sep);
}

test("工作树视图读取真实仓库的工作树与提交图", async ({ page }) => {
  const repoPath = await openWorktreeLane(page);

  // The old sample graph is gone: this view is bound to the real repository.
  await expect(page.getByText("示例数据，不是本机仓库状态")).toHaveCount(0);
  await expect(page.getByTestId("wt-error")).toHaveCount(0);

  const items = page.getByTestId("wt-item");
  await expect(items).toHaveCount(1);
  const main = items.first();
  await expect(main).toHaveAttribute("data-main", "true");
  await expect(main.getByTestId("wt-item-branch")).toContainText("main");
  await expect(main.getByTestId("wt-item-state")).toContainText("干净");
  await expect(main.getByTestId("wt-item-path")).toHaveText(repoPath);
  // The main worktree is never removable from this panel.
  await expect(main.getByTestId("wt-item-remove")).toHaveCount(0);

  // Four commits with one merge, bottom-up: newest (the merge) on the first row.
  const rows = page.locator(".scm-row");
  await expect(rows).toHaveCount(4);
  await expect(rows.first()).toContainText("merge: topic");
  await expect(rows.first()).toContainText("main");
  await expect(page.locator(".scm-node")).toHaveCount(4);
  await expect(page.locator(".scm-edge")).toHaveCount(4);

  const newestBox = (await rows.first().boundingBox())!;
  const oldestBox = (await rows.last().boundingBox())!;
  expect(newestBox.y).toBeLessThan(oldestBox.y);

  // Selecting the merge commit exposes its two parents and the association to
  // the worktree whose HEAD is that commit.
  await rows.first().click();
  const detail = page.getByTestId("wt-detail");
  await expect(detail).toContainText("合并 2 条历史");
  await expect(detail).toContainText("关联工作树：demo");
  await expect(page.getByTestId("wt-create-from-commit")).toBeVisible();
});

test("从提交创建真实工作树，并支持安全删除与强制确认", async ({ page }) => {
  const repoPath = await openWorktreeLane(page);

  await page.getByTestId("wt-new-button").click();
  const form = page.getByTestId("wt-form");
  await expect(form).toBeVisible();
  await page.getByTestId("wt-form-branch").fill("wt/e2e");
  // The suggested directory follows the branch below the repository sibling.
  const expectedPath = path.join(repoPath, "..", "demo-worktrees", "wt-e2e");
  await expect(page.getByTestId("wt-form-path")).toHaveValue(expectedPath);
  await page.getByTestId("wt-form-open").uncheck();
  await page.getByTestId("wt-form-submit").click();

  await expect(page.getByTestId("wt-notice")).toContainText("已创建工作树");
  await expect(page.getByTestId("wt-item")).toHaveCount(2);
  expect(existsSync(path.join(expectedPath, "c.txt"))).toBe(true);
  expect(git(repoPath, "rev-parse", "--abbrev-ref", "HEAD")).toBe("main");

  const created = page.getByTestId("wt-item").filter({ hasText: "wt/e2e" });
  await expect(created.getByTestId("wt-item-branch")).toHaveText("wt/e2e");
  await expect(created.getByTestId("wt-item-state")).toContainText("干净");
  await expect(created.getByTestId("wt-item-remove")).toBeEnabled();

  // A plain removal of a dirty worktree is refused, and the refusal is an
  // explicit inline confirmation instead of a silent delete.
  writeFileSync(path.join(expectedPath, "draft.txt"), "unsaved\n");
  await created.getByTestId("wt-item-remove").click();
  const confirm = created.getByTestId("wt-force-remove");
  await expect(confirm).toBeVisible();
  await created.getByTestId("wt-force-cancel").click();
  await expect(created.getByTestId("wt-force-remove")).toHaveCount(0);
  expect(existsSync(expectedPath)).toBe(true);

  await created.getByTestId("wt-item-remove").click();
  await created.getByTestId("wt-force-remove").click();
  await expect(page.getByTestId("wt-item")).toHaveCount(1);
  expect(existsSync(expectedPath)).toBe(false);
  // The branch survives a worktree deletion.
  expect(git(repoPath, "rev-parse", "--verify", "refs/heads/wt/e2e")).not.toBe("");
});

test("在此新建会话打开预填该工作树目录的对话框", async ({ page }) => {
  const repoPath = await openWorktreeLane(page);
  const seeded = path.join(workspace.root, "seeded-wt");
  git(repoPath, "worktree", "add", "-b", "wt/seeded", "--", seeded, "HEAD");

  await page.getByTestId("wt-refresh").click();
  const seededItem = page.getByTestId("wt-item").filter({ hasText: "wt/seeded" });
  await expect(seededItem).toHaveCount(1);
  await seededItem.getByTestId("wt-item-open").click();

  const dialog = page.getByTestId("new-session-dialog");
  await expect(dialog).toBeVisible();
  // The ordinary existing-directory form is prefilled with the worktree path.
  await expect(page.getByTestId("new-session-mode-existing")).toHaveAttribute("aria-pressed", "true");
  await expect(page.getByTestId("new-session-cwd")).toHaveValue(seeded);
  await dialog.getByRole("button", { name: "取消" }).click();
  await expect(dialog).toHaveCount(0);
});

test("390px 窄屏工作树面板不横向溢出", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(server!.url);
  await page.getByTestId("sidebar-toggle").click();
  await page.getByRole("button", { name: "工作树", exact: true }).click();
  await expect(page.getByTestId("wt-panel")).toBeVisible();
  await expect(page.getByTestId("wt-graph")).toBeVisible();

  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth > window.innerWidth,
  );
  expect(overflow).toBe(false);
  await expect(page.locator(".scm-row-sha").first()).toBeHidden();

  await page.getByTestId("wt-new-button").click();
  await expect(page.getByTestId("wt-form")).toBeVisible();
  const formOverflow = await page.evaluate(
    () => document.documentElement.scrollWidth > window.innerWidth,
  );
  expect(formOverflow).toBe(false);
});
