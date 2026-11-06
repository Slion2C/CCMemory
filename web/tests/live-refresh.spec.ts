import { test, expect, type Page } from "@playwright/test";
import {
  buildServerBinary,
  createWorkspace,
  startServer,
  stopServer,
  removeWorkspace,
  type Workspace,
  type ServerHandle,
} from "./helpers";
let workspace: Workspace, server: ServerHandle;
test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-hub-ui-");
  server = await startServer({ workspace });
});
test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});
async function mount(page: Page, options: { recovery?: boolean } = {}) {
  const counts: Record<string, number> = {};
  let expiry = "2099-11-03T10:00:00Z";
  let state = "stopped",
    selected = false,
    deleted = false,
    checkpointRequest: {
      id: string;
      deviceId: string;
      createdAt: string;
    } | null = null;
  const commands: Record<string, unknown>[] = [];
  const target = (evidence: string) => ({
    runtime: {
      deviceId: "a",
      runtimeId: "rt-a",
      generation: 1,
      machineId: "machine-a",
    },
    copy: {
      copyId: "copy-a",
      deviceId: "a",
      homeId: "home-a",
      fileInstanceId: "file-a",
      nativeKey: "native",
      lineageId: "hub-one",
    },
    evidenceIds: [evidence],
  });
  await page.addInitScript(() => {
    const streams: EventTarget[] = [];
    Object.assign(window, { testStreams: streams });
    class FakeEvents extends EventTarget {
      constructor(_url: string) {
        super();
        streams.push(this);
        queueMicrotask(() => this.dispatchEvent(new Event("open")));
      }
      close() {
        streams.splice(streams.indexOf(this), 1);
      }
    }
    Object.assign(window, { EventSource: FakeEvents });
  });
  await page.route("**/api/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    counts[path] = (counts[path] ?? 0) + 1;
    const view = {
      id: "hub-one",
      title: "Hub 验收会话",
      agent: "claude",
      repoKey: "git:github.com/acme/demo",
      workspace: { deviceId: "a", cwd: "E:/project/demo" },
      updatedAt: "2026-11-03T10:00:00Z",
      state: {
        lineageId: "hub-one",
        currentRun: "run-one",
        runs: {
          "run-one": {
            id: "run-one",
            state,
            runtime: { deviceId: "a", runtimeId: "rt-a", generation: 1 },
            copyId: "copy-a",
          },
        },
        historyHead: {
          historyOffset: 800,
          recordCount: 8,
          chainHash: "head-8",
        },
        // Both derived fields are server hints. The explicit recovery map below is
        // what lets the UI show a known snapshot; raw checkpoint labels alone never do.
        recoverable: true,
        recoverableCheckpoint: "checkpoint-head",
        recovery:
          options.recovery === false
            ? undefined
            : {
                "checkpoint-head": {
                  effectiveRecoverability: "verified",
                  evidenceIds: ["acc-head"],
                  targets: [target("acc-head")],
                },
                "checkpoint-promoted": {
                  effectiveRecoverability: "verified",
                  evidenceIds: ["acc-promoted"],
                  targets: [target("acc-promoted")],
                },
                "checkpoint-empty": {
                  effectiveRecoverability: "verified",
                  evidenceIds: [],
                  targets: [],
                },
                "checkpoint-old": {
                  effectiveRecoverability: "verified",
                  evidenceIds: ["acc-old"],
                  targets: [target("acc-old")],
                },
                "checkpoint-history": {
                  effectiveRecoverability: "partial",
                  evidenceIds: [],
                  targets: [],
                },
                "checkpoint-archived": {
                  effectiveRecoverability: "verified",
                  evidenceIds: ["acc-archive"],
                  targets: [target("acc-archive")],
                },
              },
        checkpoints: {
          "checkpoint-head": {
            coversThrough: {
              historyOffset: 800,
              recordCount: 8,
              chainHash: "head-8",
            },
            recoverability: "verified",
            captureMode: "live",
            archived: false,
          },
          // A raw partial claim plus a full derived proof and the exact head triple
          // must display as a known snapshot.
          "checkpoint-promoted": {
            coversThrough: {
              historyOffset: 800,
              recordCount: 8,
              chainHash: "head-8",
            },
            recoverability: "partial",
            captureMode: "quiesced",
            archived: false,
          },
          // A verified hint with empty evidence is still not ready.
          "checkpoint-empty": {
            coversThrough: {
              historyOffset: 800,
              recordCount: 8,
              chainHash: "head-8",
            },
            recoverability: "verified",
            captureMode: "live",
            archived: false,
          },
          "checkpoint-old": {
            coversThrough: {
              historyOffset: 500,
              recordCount: 5,
              chainHash: "old-5",
            },
            recoverability: "verified",
            captureMode: "quiesced",
            archived: false,
          },
          "checkpoint-history": {
            coversThrough: {
              historyOffset: 600,
              recordCount: 6,
              chainHash: "hist-6",
            },
            recoverability: "partial",
            captureMode: "live",
            archived: false,
          },
          "checkpoint-archived": {
            coversThrough: {
              historyOffset: 700,
              recordCount: 7,
              chainHash: "arch-7",
            },
            recoverability: "verified",
            captureMode: "quiesced",
            archived: true,
          },
        },
        checkpointRequest: checkpointRequest ?? undefined,
        lease: {
          mode: state === "running" ? "managed" : "observed",
          leaseId: "lease-one",
          epoch: 3,
          runtime: { deviceId: "a", runtimeId: "rt-a", generation: 1 },
          expiresAt: expiry,
        },
      },
      copies: [{ copyId: "copy-a", deviceId: "a", nativeKey: "native" }],
    };
    const other = {
      id: "hub-two",
      title: "另一个仓库会话",
      agent: "codex",
      repoKey: "git:github.com/acme/other",
      workspace: { deviceId: "b", cwd: "E:/project/other" },
      updatedAt: "2026-11-03T09:00:00Z",
      state: {
        lineageId: "hub-two",
        runs: {},
        historyHead: { historyOffset: 0, recordCount: 0, chainHash: "empty" },
        recoverable: false,
      },
      copies: [],
    };
    const created = {
      id: "hub-three",
      title: "新建的空会话",
      agent: "claude",
      repoKey: "local:hub:hub-three",
      updatedAt: "2026-11-03T08:00:00Z",
      state: {
        lineageId: "hub-three",
        runs: {},
        historyHead: { historyOffset: 0, recordCount: 0, chainHash: "empty" },
        recoverable: false,
      },
      copies: [],
    };
    const bodies: Record<string, unknown> = {
      "/api/auth/status": {
        mode: "hub",
        authenticated: true,
        admin: true,
        allowedRepos: ["*"],
      },
      "/api/hub/sessions": deleted ? [] : [view, other, created],
      "/api/hub/devices": {
        devices: [
          {
            id: "a",
            name: "Runner A",
            online: true,
            runtimeId: "rt-a",
            os: "windows",
          },
          {
            id: "b",
            name: "Runner B",
            online: true,
            runtimeId: "rt-b",
            os: "windows",
          },
        ],
      },
      "/api/hub/candidates": {
        candidates: [
          {
            id: "candidate-one",
            deviceId: "a",
            nativeKey: "native",
            title: "本地候选会话",
            agent: "claude",
            cwd: "E:/repo",
            selected,
            present: true,
            syncedRecords: selected ? 12 : 0,
            lineageId: selected ? "hub-one" : undefined,
          },
        ],
      },
      "/api/sessions": { sessions: [], repositories: [] },
    };
    if (
      path === "/api/hub/sessions/hub-one" &&
      route.request().method() === "DELETE"
    ) {
      deleted = true;
      await route.fulfill({ json: { ok: true } });
      return;
    }
    if (path === "/api/hub/listening") {
      selected = route.request().postDataJSON().selected;
      await route.fulfill({ json: {} });
      return;
    }
    if (path.endsWith("/commands")) {
      const body = route.request().postDataJSON();
      commands.push(body);
      if (body.action === "checkpoint") {
        checkpointRequest = {
          id: body.requestId,
          deviceId: "a",
          createdAt: "2026-11-03T10:00:00Z",
        };
      } else {
        state = body.action === "stop" ? "stopping" : "pending";
      }
      await route.fulfill({ json: { id: "request-one", phase: "pending" } });
      return;
    }
    await route.fulfill({ json: bodies[path] ?? {} });
  });
  await page.goto(server.url);
  await page
    .getByRole("button", { name: "Hub 验收会话", exact: false })
    .click();
  await expect(
    page.getByRole("combobox", { name: "执行 Runner" }),
  ).toBeVisible();
  await page.waitForTimeout(700);
  return {
    counts,
    commands,
    expireLease: () => {
      expiry = "2000-01-01T00:00:00Z";
    },
    setRunning: () => {
      state = "running";
    },
    setPending: () => {
      state = "pending";
    },
  };
}
async function signal(page: Page, resource: string, times = 1) {
  await page.evaluate(
    ({ resource, times }) => {
      const streams = (window as unknown as { testStreams: EventTarget[] })
        .testStreams;
      for (let i = 0; i < times; i++)
        streams[0].dispatchEvent(
          new MessageEvent("change", { data: JSON.stringify({ resource }) }),
        );
    },
    { resource, times },
  );
}
test("只有手动刷新请求 Runner 扫描，SSE 和页面重载只读缓存", async ({
  page,
}) => {
  const f = await mount(page);
  expect(f.counts["/api/hub/scan"] ?? 0).toBe(0);
  await signal(page, "directory", 3);
  await page.waitForTimeout(700);
  expect(f.counts["/api/hub/scan"] ?? 0).toBe(0);
  await page.getByRole("button", { name: "刷新会话", exact: true }).click();
  await expect.poll(() => f.counts["/api/hub/scan"] ?? 0).toBe(1);
  await signal(page, "directory", 3);
  await page.waitForTimeout(700);
  expect(f.counts["/api/hub/scan"]).toBe(1);
});
test("Hub 页面空闲无高频轮询，执行通知合并刷新", async ({ page }) => {
  const f = await mount(page),
    before = { ...f.counts };
  await page.waitForTimeout(6200);
  expect(f.counts).toEqual(before);
  expect(f.counts["/api/status"]).toBeUndefined();
  expect(f.counts["/api/sessions"]).toBeUndefined();
  f.setPending();
  await signal(page, "executions", 30);
  await expect(
    page.getByText("Runner A · 等待 Runner 准备", { exact: true }),
  ).toBeVisible();
  expect(f.counts["/api/hub/sessions"]).toBe(before["/api/hub/sessions"] + 1);
});
test("隐藏页面暂停刷新，恢复与 SSE 重连补同步", async ({ page }) => {
  const f = await mount(page),
    before = { ...f.counts };
  await page.evaluate(() => {
    Object.defineProperty(document, "hidden", {
      configurable: true,
      value: true,
    });
    document.dispatchEvent(new Event("visibilitychange"));
    window.dispatchEvent(
      new CustomEvent("agentrepo-change", { detail: "all" }),
    );
  });
  await page.waitForTimeout(700);
  expect(f.counts).toEqual(before);
  f.setPending();
  await page.evaluate(() => {
    Object.defineProperty(document, "hidden", {
      configurable: true,
      value: false,
    });
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await expect(
    page.getByText("Runner A · 等待 Runner 准备", { exact: true }),
  ).toBeVisible();
  await page.waitForTimeout(250);
  const after = f.counts["/api/hub/sessions"];
  await page.evaluate(() =>
    (
      window as unknown as { testStreams: EventTarget[] }
    ).testStreams[0].dispatchEvent(new Event("open")),
  );
  await expect.poll(() => f.counts["/api/hub/sessions"]).toBe(after + 1);
});
test("本地候选显式导入和停止监听", async ({ page }) => {
  await mount(page);
  await page
    .getByRole("button", { name: "Runner 本地会话", exact: true })
    .click();
  await expect(page.getByText("未导入", { exact: true })).toBeVisible();
  const request = page.waitForRequest(
    (r) => r.url().endsWith("/listening") && r.method() === "POST",
  );
  await page.getByRole("button", { name: "导入并监听", exact: true }).click();
  expect((await request).postDataJSON()).toEqual({
    deviceId: "a",
    id: "candidate-one",
    selected: true,
  });
  await expect(
    page.getByRole("button", { name: "停止监听", exact: true }),
  ).toBeVisible();
  await page.getByRole("button", { name: "停止监听", exact: true }).click();
  await expect(page.getByText("未导入", { exact: true })).toBeVisible();
});
test("Hub 会话按设备和路径分组", async ({ page }) => {
  await mount(page);
  await expect(
    page.getByRole("button", {
      name: "折叠仓库 Runner A · E:/project/demo",
    }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", {
      name: "折叠仓库 Runner B · E:/project/other",
    }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "折叠仓库 Hub 新建会话" }),
  ).toBeVisible();
  await page
    .getByRole("button", { name: "折叠仓库 Runner A · E:/project/demo" })
    .click();
  await expect(
    page.getByRole("button", { name: "Hub 验收会话", exact: false }),
  ).not.toBeVisible();
  await expect(
    page.getByRole("button", { name: "另一个仓库会话", exact: false }),
  ).toBeVisible();
  await page
    .getByRole("button", { name: "展开仓库 Runner A · E:/project/demo" })
    .click();
  await expect(
    page.getByRole("button", { name: "Hub 验收会话", exact: false }),
  ).toBeVisible();
  await page.getByLabel("搜索会话").fill("E:/project/other");
  await expect(
    page.getByRole("button", { name: "Hub 验收会话", exact: false }),
  ).not.toBeVisible();
  await expect(
    page.getByRole("button", { name: "另一个仓库会话", exact: false }),
  ).toBeVisible();
});

test("本地候选支持过滤搜索", async ({ page }) => {
  await mount(page);
  await page
    .getByRole("button", { name: "Runner 本地会话", exact: true })
    .click();
  const search = page.getByLabel("搜索本地会话");
  await search.fill("no-such-session");
  await expect(page.getByText("没有匹配的本地会话。")).toBeVisible();
  await expect(
    page.getByText("本地候选会话", { exact: true }),
  ).not.toBeVisible();
  await search.fill("E:/repo");
  await expect(page.getByText("本地候选会话", { exact: true })).toBeVisible();
});
test("删除 Hub 会话需要二次确认", async ({ page }) => {
  await mount(page);
  await page.locator("summary").filter({ hasText: "删除会话" }).click();
  await page.getByRole("button", { name: "删除会话", exact: true }).click();
  await expect(page.getByText("此操作不可撤销。")).toBeVisible();
  const request = page.waitForRequest(
    (r) =>
      r.url().endsWith("/api/hub/sessions/hub-one") && r.method() === "DELETE",
  );
  await page.getByRole("button", { name: "确认删除", exact: true }).click();
  await request;
  await expect(page.getByText("选择一个会话", { exact: true })).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Hub 验收会话", exact: false }),
  ).not.toBeVisible();
});
test("停止后选择其他 Runner 启动，租约与执行位置分开展示", async ({ page }) => {
  await mount(page);
  await expect(
    page.getByText("Runner A · 已确认停止", { exact: true }),
  ).toBeVisible();
  await expect(
    page
      .getByRole("region", { name: "会话租约" })
      .getByText("观察租约 · Runner A", { exact: true }),
  ).toBeVisible();
  await page.getByRole("combobox", { name: "执行 Runner" }).selectOption("b");
  const request = page.waitForRequest(
    (r) =>
      r.url().endsWith("/sessions/hub-one/commands") && r.method() === "POST",
  );
  await page
    .getByRole("button", { name: "在所选 Runner 启动", exact: true })
    .click();
  expect((await request).postDataJSON()).toMatchObject({
    action: "start",
    deviceId: "b",
  });
  await expect(
    page.getByRole("button", { name: "停止运行", exact: true }),
  ).not.toBeVisible();
});
test("桌面与窄屏展示 Hub 会话和租约，无横向溢出", async ({ page }) => {
  await mount(page);
  await page.screenshot({ path: "../work/hub-desktop.png" });
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(
    page.getByRole("combobox", { name: "执行 Runner" }),
  ).toBeVisible();
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= innerWidth,
    ),
  ).toBe(true);
  await page.screenshot({ path: "../work/hub-mobile.png" });
});

test("运行中先停止才能换 Runner，终端保留操作高度", async ({ page }) => {
  const f = await mount(page);
  f.setRunning();
  await signal(page, "executions");
  await expect(
    page.getByRole("button", { name: "停止运行", exact: true }),
  ).toBeVisible();
  await expect(page.getByRole("combobox", { name: "执行 Runner" })).toHaveCount(
    0,
  );
  const box = await page.getByTestId("terminal-host").boundingBox();
  expect(box?.height).toBeGreaterThan(250);
});

test("观察租约蓝色，执行租约绿色，到期后不显示有效租约", async ({ page }) => {
  const f = await mount(page);
  const row = page
    .locator(".hub-session-button")
    .filter({ hasText: "Hub 验收会话" });
  await expect(row).toHaveAttribute("data-lease-mode", "observed");
  await expect(row.locator(".lease-badge")).toHaveText("观察租约 · Runner A");
  await expect(row.locator(".lease-badge")).toHaveCSS(
    "color",
    "rgb(24, 90, 157)",
  );
  f.setRunning();
  await signal(page, "executions");
  await expect(row).toHaveAttribute("data-lease-mode", "managed");
  await expect(row.locator(".lease-badge")).toHaveText("执行租约 · Runner A");
  await expect(row.locator(".lease-badge")).toHaveCSS(
    "color",
    "rgb(35, 90, 72)",
  );
  await page.screenshot({ path: "../work/hub-managed-lease.png" });
  f.expireLease();
  await signal(page, "executions");
  await expect(row).toHaveAttribute("data-lease-mode", "none");
  await expect(row.locator(".lease-badge")).toHaveText("无有效租约");
});

test("手动保存原生检查点发送请求并显示等待", async ({ page }) => {
  const f = await mount(page);
  await page.getByRole("button", { name: "保存原生检查点" }).click();
  await expect(
    page.getByRole("region", { name: "原生检查点" }).getByRole("status"),
  ).toContainText("已请求保存");
  expect(f.commands).toContainEqual(
    expect.objectContaining({ action: "checkpoint" }),
  );
  await expect(
    page.getByRole("button", { name: "等待 Runner 保存" }),
  ).toBeDisabled();
});

test("检查点状态来自派生证据：已验证快照、落后、部分与归档", async ({
  page,
}) => {
  await mount(page);
  await page.locator(".checkpoint-list summary").click();
  const rows = page.locator(".checkpoint-list li");
  await expect(rows).toHaveCount(6);

  const head = page.locator('[data-checkpoint-id="checkpoint-head"]');
  await expect(head).toContainText("第 8 条记录");
  await expect(head).toContainText("已验证快照");
  await expect(head).toContainText("当前已验证快照");
  await expect(head).toContainText("证据 1 条 · 验证目标 1 个");
  await expect(head).toHaveAttribute("data-checkpoint-status", "recoverable");

  // Raw "partial" plus a complete derived proof and exact head is a known snapshot.
  const promoted = page.locator('[data-checkpoint-id="checkpoint-promoted"]');
  await expect(promoted).toContainText("第 8 条记录");
  await expect(promoted).toContainText("已验证快照");
  await expect(promoted).not.toContainText("当前已验证快照");
  await expect(promoted).toHaveAttribute(
    "data-checkpoint-status",
    "recoverable",
  );

  // A verified hint with no accepted evidence IDs is partial, not ready.
  const empty = page.locator('[data-checkpoint-id="checkpoint-empty"]');
  await expect(empty).toContainText("部分证据");
  await expect(empty).not.toContainText("已验证快照");
  await expect(empty).not.toContainText("验证目标");
  await expect(empty).toHaveAttribute("data-checkpoint-status", "partial");

  // Explicit proof for an older head still displays as behind.
  const old = page.locator('[data-checkpoint-id="checkpoint-old"]');
  await expect(old).toContainText("落后历史头");
  await expect(old).toHaveAttribute("data-checkpoint-status", "behind");

  const history = page.locator('[data-checkpoint-id="checkpoint-history"]');
  await expect(history).toContainText("部分证据");
  await expect(history).toHaveAttribute("data-checkpoint-status", "partial");

  const archived = page.locator('[data-checkpoint-id="checkpoint-archived"]');
  await expect(archived).toContainText("已归档");
  await expect(archived).toHaveAttribute("data-checkpoint-status", "archived");

  await expect(page.locator(".checkpoint-summary")).toContainText(
    "已验证快照覆盖第 8 条记录",
  );
});

test("缺少服务端派生证据时，原始标签和可恢复标志不能显示为已验证快照", async ({
  page,
}) => {
  await mount(page, { recovery: false });
  await page.locator(".checkpoint-list summary").click();
  await expect(page.locator(".checkpoint-summary")).toContainText(
    "没有覆盖当前历史头的已验证快照",
  );
  await expect(
    page.locator(".checkpoint-badge").filter({ hasText: "已验证快照" }),
  ).toHaveCount(0);
  await expect(page.locator(".checkpoint-current")).toHaveCount(0);
  await expect(
    page.getByRole("region", { name: "原生检查点" }),
  ).not.toContainText("可恢复");
  await expect(
    page.locator('[data-checkpoint-id="checkpoint-head"]'),
  ).toContainText("部分证据");
});

test("历史部分证据可查看，但检查点行没有启动或交接操作", async ({ page }) => {
  await mount(page);
  await page.locator(".checkpoint-list summary").click();
  const history = page.locator('[data-checkpoint-id="checkpoint-history"]');
  await expect(history).toContainText("部分证据");
  await expect(history.getByRole("button")).toHaveCount(0);
});

test("启动请求不提交检查点原始标签或证据字段", async ({ page }) => {
  const f = await mount(page);
  await page.getByRole("combobox", { name: "执行 Runner" }).selectOption("b");
  const request = page.waitForRequest(
    (r) =>
      r.url().endsWith("/sessions/hub-one/commands") && r.method() === "POST",
  );
  await page
    .getByRole("button", { name: "在所选 Runner 启动", exact: true })
    .click();
  const payload = (await request).postDataJSON();
  expect(payload).toEqual({
    action: "start",
    deviceId: "b",
    requestId: expect.any(String),
    recoveryConfirmed: false,
  });
  await expect.poll(() => f.commands.length).toBe(1);
  expect(JSON.stringify(f.commands)).not.toMatch(
    /proofAccepted|recoverability|evidenceIds/i,
  );
});
