import { test, expect } from "@playwright/test";
import { mkdirSync, writeFileSync } from "node:fs";
import path from "node:path";
import {
  buildServerBinary,
  createWorkspace,
  openSessionHistory,
  removeWorkspace,
  startServer,
  stopServer,
  writeCodexTranscript,
  type ServerHandle,
  type Workspace,
} from "./helpers";

// Real catalog and metadata APIs, synthetic transcripts, no Agent execution.
let workspace: Workspace;
let server: ServerHandle | undefined;
let url = "";
let project = "";

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-layout-");
  const titles = ["整理左侧导航", "验证终端交互", "同名项目中的会话"];
  const index: string[] = [];
  for (let i = 0; i < titles.length; i++) {
    const id = `${i + 1}1111111-1111-4111-8111-111111111111`;
    const cwd = path.join(workspace.root, i < 2 ? "first" : "second", "app");
    if (i === 0) project = cwd;
    mkdirSync(cwd, { recursive: true });
    writeCodexTranscript(
      path.join(workspace.codexHome, "sessions", `rollout-layout-${i}.jsonl`),
      [
        { type: "session_meta", payload: { id, cwd } },
        {
          type: "response_item",
          timestamp: "2026-10-31T10:00:00Z",
          payload: {
            type: "message",
            role: "user",
            content: [{ type: "input_text", text: titles[i] }],
          },
        },
      ],
    );
    index.push(JSON.stringify({ id, thread_name: titles[i] }));
  }
  writeFileSync(
    path.join(workspace.codexHome, "session_index.jsonl"),
    index.join("\n") + "\n",
  );
  server = await startServer({ workspace });
  url = server.url;
});

test.afterAll(async () => {
  await stopServer(server);
  removeWorkspace(workspace);
});

test("左侧项目会话 + 右侧工作区保持两栏，搜索不会关闭当前会话", async ({
  page,
}) => {
  await page.goto(url);
  const nav = page.getByRole("complementary", { name: "会话导航" });
  const card = page
    .getByTestId("session-card")
    .filter({ hasText: "整理左侧导航" });
  await card.locator(".session-select").click();
  const panel = page.getByTestId("session-panel");
  const sidebarBounds = (await nav.boundingBox())!;
  const panelBounds = (await panel.boundingBox())!;
  expect(sidebarBounds.width).toBe(380);
  expect(panelBounds.x).toBe(sidebarBounds.width);
  expect(panelBounds.width).toBe(1440 - sidebarBounds.width);
  await expect(card.locator(".session-select")).toHaveAttribute(
    "aria-pressed",
    "true",
  );

  await page.getByTestId("search-input").fill("不会命中的搜索");
  await expect(page.getByTestId("search-empty")).toBeVisible();
  await expect(page.getByTestId("panel-title")).toHaveText("整理左侧导航");
  await page.getByTestId("search-input").press("Escape");
  await expect(page.getByTestId("session-card")).toHaveCount(3);
  await expect(panel).toBeVisible();

  await page.getByTestId("sidebar-toggle").click();
  await expect(nav).toBeHidden();
  expect((await panel.boundingBox())!.width).toBe(1440);
  await page.getByTestId("sidebar-toggle").click();
  await expect(nav).toBeVisible();
  const status = await (await page.request.get(url + "/api/status")).json();
  expect(status.launches ?? []).toHaveLength(0);
});

test("项目独立折叠，搜索自动展开匹配，筛选仍以完整路径区分同名项目", async ({
  page,
}) => {
  await page.goto(url);
  await expect(page.getByTestId("project-group")).toHaveCount(2);
  const group = page.getByRole("region", {
    name: `项目 ${project}`,
    exact: true,
  });
  await group
    .getByRole("button", { name: "折叠项目 app", exact: true })
    .click();
  await expect(group.getByTestId("session-card")).toHaveCount(0);
  await expect(page.getByTestId("session-card")).toHaveCount(1);
  await page.getByTestId("search-input").fill("整理左侧导航");
  await expect(group.getByTestId("session-card")).toHaveCount(1);
  await page.getByTestId("search-clear").click();
  await expect(page.getByTestId("project-group")).toHaveCount(2);
  await expect(group.getByTestId("session-card")).toHaveCount(0);
  await group
    .getByRole("button", { name: "展开项目 app", exact: true })
    .click();
  await page.getByRole("button", { name: "筛选项目" }).click();
  const projectLabel = `${path.basename(project)} · ${path.basename(path.dirname(project))}`;
  await page
    .locator('.project-filter-popover [role="option"]')
    .filter({ hasText: projectLabel })
    .click();
  await expect(page.getByTestId("session-card")).toHaveCount(2);
});

test("会话选项提供管理操作，收藏视图可直接继续选择会话", async ({ page }) => {
  await page.goto(url);
  const card = page
    .getByTestId("session-card")
    .filter({ hasText: "整理左侧导航" });
  await expect(card.getByTestId("favorite-toggle")).toBeHidden();
  await card.getByTestId("session-options").click();
  await card.getByTestId("favorite-toggle").click();
  await expect(card.getByTestId("pinned-badge")).toBeVisible();
  await card.getByTestId("favorite-toggle").press("Escape");
  await expect(card.getByTestId("session-options")).toBeFocused();
  await expect(card.getByTestId("favorite-toggle")).toBeHidden();
  await page.getByRole("button", { name: "收藏会话列表" }).click();
  await expect(page.getByTestId("session-card")).toHaveCount(1);
  await card.locator(".session-select").click();
  await expect(page.getByTestId("panel-title")).toHaveText("整理左侧导航");
  // Leave shared fixture metadata as it was for the other tests.
  await card.getByTestId("session-options").click();
  await card.getByTestId("favorite-toggle").click();
  await expect(page.getByTestId("session-card")).toHaveCount(0);
  await expect(page.getByTestId("panel-title")).toHaveText("整理左侧导航");
});

test("窄屏会话导航作为抽屉；键盘可退出，选中后右侧占满屏幕", async ({
  page,
}) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(url);
  const nav = page.getByRole("complementary", { name: "会话导航" });
  const toggle = page.getByTestId("sidebar-toggle");
  await expect(nav).toBeHidden();
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
  await toggle.click();
  await expect(nav).toBeVisible();
  await expect(nav.getByRole("button", { name: "收起会话导航" })).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(nav.locator(".sidebar-help > summary")).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(nav).toBeHidden();
  await expect(toggle).toBeFocused();
  await toggle.click();
  await nav.getByRole("button", { name: "收起会话导航" }).click();
  await expect(nav).toBeHidden();
  await expect(toggle).toBeFocused();
  await toggle.click();
  await page
    .getByRole("button", { name: "关闭会话导航", exact: true })
    .click({ position: { x: 375, y: 420 } });
  await expect(nav).toBeHidden();
  await expect(toggle).toBeFocused();
  await toggle.click();
  await nav
    .getByTestId("session-card")
    .first()
    .locator(".session-select")
    .click();
  await expect(nav).toBeHidden();
  await expect(page.getByTestId("session-panel")).toBeVisible();
  // Re-open the catalog to reach the selected card's history menu entry.
  await toggle.click();
  await expect(nav).toBeVisible();
  await openSessionHistory(page);
  await expect(page.getByTestId("history-panel")).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(
    390,
  );
  expect((await page.getByTestId("session-panel").boundingBox())!.width).toBe(
    390,
  );
});


