import { test, expect } from "@playwright/test";
import {
  buildServerBinary,
  createWorkspace,
  startServer,
  stopServer,
  removeWorkspace,
  type Workspace,
  type ServerHandle,
} from "./helpers";
let workspace: Workspace;
let server: ServerHandle;
test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("live-status-ui-");
  server = await startServer({ workspace });
});
test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});
for (const status of [
  "current",
  "stale",
  "missing",
  "invalid",
  "incomplete",
] as const) {
  test(`live diagnostics ${status} separates accepted and selfreported offsets`, async ({
    page,
  }) => {
    await page.route("**/api/**", async (route) => {
      const path = new URL(route.request().url()).pathname;
      let body: unknown = {};
      if (path === "/api/auth/status")
        body = {
          mode: "hub",
          admin: true,
          authenticated: true,
          allowedRepos: ["*"],
        };
      else if (path === "/api/hub/sessions")
        body = [
          {
            id: "diag",
            title: "Diagnostic fixture",
            agent: "codex",
            repoKey: "local:fixture",
            copies: [],
            state: {
              lineageId: "diag",
              historyHead: { recordCount: 0, historyOffset: 0, chainHash: "" },
              runs: {},
              checkpoints: {},
            },
          },
        ];
      else if (path.endsWith("/live-status"))
        body =
          status === "invalid"
            ? {}
            : status === "incomplete"
              ? { status: "current", report: { projection: {} } }
              : status === "missing"
                ? { status }
                : {
                    status,
                    receivedAt: "2026-11-05T08:00:00Z",
                    report: {
                      projection: {
                        pending: "none",
                        sourceOffset: 1000,
                        ackOffset: 700,
                        errorCode: "none",
                      },
                      delta: {
                        pending: "baseline-required",
                        sourceOffset: 1000,
                        ackOffset: 0,
                        errorCode: "baseline_required",
                      },
                    },
                    projectionHead: { offset: 800, generation: 1 },
                    projectionBacklog: 200,
                  };
      else if (path === "/api/hub/devices") body = { devices: [] };
      else if (path === "/api/hub/candidates") body = { candidates: [] };
      else if (path === "/api/status") body = { mode: "hub", launches: [] };
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify(body),
      });
    });
    await page.goto(server.url);
    await page.getByRole("button", { name: /Diagnostic fixture/ }).click();
    await page.getByTestId("hub-more-actions").click();
    await page.getByTestId("hub-open-tools").click();
    await page.getByTestId("session-diagnostics").locator("summary").click();
    const panel = page.getByRole("region", { name: "实时同步诊断" });
    await expect(panel).toContainText("不构成原生恢复证明");
    if (status === "invalid" || status === "incomplete") {
      await expect(
        panel.getByRole("status", { name: "同步诊断状态" }),
      ).toContainText("诊断暂时不可用");
      await expect(panel).not.toContainText("已收到当前 Runner 报告");
    } else if (status === "missing")
      await expect(panel).toContainText("尚无当前 Runner 报告");
    else {
      await expect(panel).toContainText("Runner 自报确认 700 B / 源 1,000 B");
      await expect(panel).toContainText("Hub 已接受：800 B");
      await expect(panel).toContainText("需要原生基线");
      await expect(panel).toContainText("未知（位置不可比较）");
      if (status === "stale") await expect(panel).toContainText("报告已过期");
    }
  });
}

for (const [errorCode, description] of [
  ["budget", "本窗口预算已用尽，等待下个窗口重试"],
  ["budget_capacity", "预算容量不足：单次上传预留超过上限，需要调整配置"],
  ["quota", "服务端限流：上传配额暂时用尽，到时间后自动重试"],
] as const) {
  test(`live diagnostics distinguishes ${errorCode}`, async ({ page }) => {
    await page.route("**/api/**", async (route) => {
      const path = new URL(route.request().url()).pathname;
      let body: unknown = {};
      if (path === "/api/auth/status")
        body = {
          mode: "hub",
          admin: true,
          authenticated: true,
          allowedRepos: ["*"],
        };
      else if (path === "/api/hub/sessions")
        body = [
          {
            id: "budget-diag",
            title: "Budget diagnostic",
            agent: "codex",
            repoKey: "local:budget",
            copies: [],
            state: {
              lineageId: "budget-diag",
              historyHead: { recordCount: 0, historyOffset: 0, chainHash: "" },
              runs: {},
              checkpoints: {},
            },
          },
        ];
      else if (path.endsWith("/live-status"))
        body = {
          status: "current",
          report: {
            projection: {
              pending: "unacknowledged",
              sourceOffset: 100,
              ackOffset: 0,
              errorCode,
            },
            delta: {
              pending: "baseline-required",
              sourceOffset: 100,
              ackOffset: 0,
              errorCode: "baseline_required",
            },
          },
        };
      else if (path === "/api/hub/devices") body = { devices: [] };
      else if (path === "/api/hub/candidates") body = { candidates: [] };
      else if (path === "/api/status") body = { mode: "hub", launches: [] };
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify(body),
      });
    });
    await page.goto(server.url);
    await page.getByRole("button", { name: /Budget diagnostic/ }).click();
    await page.getByTestId("hub-more-actions").click();
    await page.getByTestId("hub-open-tools").click();
    await page.getByTestId("session-diagnostics").locator("summary").click();
    const panel = page.getByRole("region", { name: "实时同步诊断" });
    await expect(panel).toContainText(description);
    await expect(panel).toContainText("不构成原生恢复证明");
  });
}

test("折叠的同步诊断不挂载面板也不轮询，展开后才读取", async ({ page }) => {
  const counts: Record<string, number> = {};
  await page.route("**/api/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    counts[path] = (counts[path] ?? 0) + 1;
    let body: unknown = {};
    if (path === "/api/auth/status")
      body = {
        mode: "hub",
        admin: true,
        authenticated: true,
        allowedRepos: ["*"],
      };
    else if (path === "/api/hub/sessions")
      body = [
        {
          id: "lazy-diag",
          title: "Lazy diagnostic fixture",
          agent: "codex",
          repoKey: "local:lazy",
          copies: [],
          state: {
            lineageId: "lazy-diag",
            historyHead: { recordCount: 0, historyOffset: 0, chainHash: "" },
            runs: {},
            checkpoints: {},
          },
        },
      ];
    else if (path.endsWith("/live-status")) body = { status: "missing" };
    else if (path === "/api/hub/devices") body = { devices: [] };
    else if (path === "/api/hub/candidates") body = { candidates: [] };
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify(body),
    });
  });
  await page.goto(server.url);
  await page.getByRole("button", { name: /Lazy diagnostic fixture/ }).click();
  await page.getByTestId("hub-more-actions").click();
  await page.getByTestId("hub-open-tools").click();
  await expect(page.getByTestId("session-diagnostics")).toBeVisible();
  await expect(
    page.getByRole("region", { name: "实时同步诊断" }),
  ).toHaveCount(0);
  await page.waitForTimeout(700);
  expect(
    counts["/api/hub/protocol/lineages/lazy-diag/live-status"] ?? 0,
  ).toBe(0);

  await page.getByTestId("session-diagnostics").locator("summary").click();
  const panel = page.getByRole("region", { name: "实时同步诊断" });
  await expect(panel).toContainText("尚无当前 Runner 报告");
  await expect
    .poll(
      () =>
        counts["/api/hub/protocol/lineages/lazy-diag/live-status"] ?? 0,
    )
    .toBeGreaterThanOrEqual(1);
});
