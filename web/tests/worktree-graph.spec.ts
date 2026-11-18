import { test, expect } from "@playwright/test";
import { mkdirSync } from "node:fs";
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

// The graph is a front-end sample; this spec only checks its layout contract.
let workspace: Workspace;
let server: ServerHandle | undefined;

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-graph-");
  const cwd = path.join(workspace.root, "demo", "app");
  mkdirSync(cwd, { recursive: true });
  writeCodexTranscript(
    path.join(workspace.codexHome, "sessions", "rollout-graph.jsonl"),
    [
      {
        type: "session_meta",
        payload: {
          id: "11111111-1111-4111-8111-111111111111",
          cwd,
        },
      },
      {
        type: "response_item",
        timestamp: "2026-11-01T10:00:00Z",
        payload: {
          type: "message",
          role: "user",
          content: [{ type: "input_text", text: "整理工作树拓扑" }],
        },
      },
    ],
  );
  server = await startServer({ workspace });
});

test.afterAll(async () => {
  await stopServer(server);
  removeWorkspace(workspace);
});

test("示例提交图自下而上排列，并可用键盘与点击选择节点", async ({ page }) => {
  const launches: string[] = [];
  page.on("request", (request) => {
    if (request.method() === "POST" && request.url().includes("/api/new")) {
      launches.push(request.url());
    }
  });

  await page.goto(server!.url);
  await page.getByRole("button", { name: "示例拓扑" }).click();

  const graph = page.getByTestId("scm-graph");
  await expect(graph).toBeVisible();
  await expect(page.getByRole("note")).toContainText("底部为起点，向上为更新");
  await expect(page.locator(".scm-node")).toHaveCount(6);
  await expect(page.locator(".scm-edge")).toHaveCount(6);

  const rows = page.locator(".scm-row");
  await expect(rows).toHaveCount(6);
  const newest = rows.first();
  const oldest = rows.last();
  await expect(newest).toContainText("main");
  await expect(newest).toContainText("HEAD");
  await expect(oldest).toContainText("初始化工作树与调度基线");

  const newestBox = (await newest.boundingBox())!;
  const oldestBox = (await oldest.boundingBox())!;
  expect(newestBox.y).toBeLessThan(oldestBox.y);

  // Dots and rows share one geometry; a fixed SVG must not drift from the rows.
  const rowCenters = await page.locator(".scm-row").evaluateAll((rows) =>
    rows.map((row) => {
      const box = row.getBoundingClientRect();
      return box.top + box.height / 2;
    }),
  );
  const dotCenters = await page.locator(".scm-node").evaluateAll((dots) =>
    dots.map((dot) => {
      const box = dot.getBoundingClientRect();
      return box.top + box.height / 2;
    }),
  );
  expect(dotCenters).toHaveLength(rowCenters.length);
  rowCenters.forEach((center, index) => {
    expect(Math.abs(center - dotCenters[index])).toBeLessThan(1.5);
  });

  const branchRow = page.locator('.scm-row[data-node-id="retry"]');
  const leaseRow = page.locator('.scm-row[data-node-id="lease"]');
  await leaseRow.focus();
  await page.keyboard.press("Enter");
  await expect(page.locator(".scm-detail")).toContainText(
    "统一锁租约与执行边界",
  );
  await branchRow.click();
  await expect(page.locator(".scm-detail")).toContainText(
    "feat/runner-worktree",
  );
  await expect(page.locator(".scm-detail")).toContainText("第 4 / 6 个提交");
  await expect(page.locator(".scm-node.selected")).toHaveCount(1);

  // Selection is local to the sample graph and never opens a real session.
  expect(launches).toHaveLength(0);
});

test("可在节点上创建分支并合并回 main，且不触发真实会话", async ({ page }) => {
  const launches: string[] = [];
  page.on("request", (request) => {
    if (request.method() === "POST" && request.url().includes("/api/new")) {
      launches.push(request.url());
    }
  });

  await page.goto(server!.url);
  await page.getByRole("button", { name: "示例拓扑" }).click();
  await page.locator('.scm-row[data-node-id="lease"]').click();

  // Branch from a commit, with the default name editable before confirming.
  await page.getByRole("button", { name: "从此提交创建分支" }).click();
  const name = page.getByLabel("新分支名称");
  await expect(name).toHaveValue("feat/6e2d4a9");
  await name.fill("feat/from-lease");
  await page.getByRole("button", { name: "创建", exact: true }).click();
  await expect(
    page.locator('.scm-row[data-node-id="lease"] .scm-ref'),
  ).toContainText("feat/from-lease");
  await expect(page.locator(".scm-notice")).toContainText("已创建分支");
  await expect(page.locator(".scm-row")).toHaveCount(6);

  // Merge the existing branch tip into main: a new two-parent commit appears on top.
  await page.locator('.scm-row[data-node-id="retry"]').click();
  await page.getByRole("button", { name: "合并到 main" }).click();
  const newest = page.locator(".scm-row").first();
  await expect(newest).toContainText("merge: feat/runner-worktree 到 main");
  await expect(newest).toContainText("HEAD");
  await expect(page.locator(".scm-row")).toHaveCount(7);
  await expect(page.locator(".scm-detail")).toContainText("合并 2 条历史");
  await expect(page.locator(".scm-notice")).toContainText("合并到 main");

  // The merged branch cannot be merged twice.
  await page.locator('.scm-row[data-node-id="retry"]').click();
  await expect(page.getByRole("button", { name: "合并到 main" })).toBeDisabled();
  await expect(page.getByRole("button", { name: "合并到 main" })).toHaveAttribute(
    "title",
    "该分支已合并",
  );

  await page.getByRole("button", { name: "重置示例" }).click();
  await expect(page.locator(".scm-row")).toHaveCount(6);
  await expect(page.locator(".scm-notice")).toContainText("已重置示例图");
  expect(launches).toHaveLength(0);
});

test("390px 抽屉内拓扑不横向溢出，并保留节点选择", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(server!.url);

  await page.getByTestId("sidebar-toggle").click();
  await page.getByRole("button", { name: "示例拓扑" }).click();
  await expect(page.getByTestId("scm-graph")).toBeVisible();

  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth > window.innerWidth,
  );
  expect(overflow).toBe(false);
  await expect(page.locator(".scm-row-sha").first()).toBeHidden();

  const row = page.locator('.scm-row[data-node-id="merge"]');
  await row.click();
  await expect(page.locator(".scm-detail")).toContainText("合并 2 条历史");
  await expect(page.locator(".scm-detail")).toContainText("第 5 / 6 个提交");
});
