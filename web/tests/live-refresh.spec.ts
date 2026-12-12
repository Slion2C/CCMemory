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
async function mount(
  page: Page,
  options: {
    recovery?: boolean;
    offlineWorkspace?: boolean;
    /** Leave the launch-settings modal open for picker interactions. */
    openSettings?: boolean;
    autoListen?: boolean;
  } = {},
) {
  const counts: Record<string, number> = {};
  let expiry = "2099-11-03T10:00:00Z";
  let recoveryFailure = "";
  let commandFailure = "";
  let replacement: Record<string, unknown> | null = null;
  let commandFailureOnce = "";
  const actions: Record<string, unknown>[] = [];
  let copies = [{ copyId: "copy-a", deviceId: "a", nativeKey: "native" }];
  let deviceCopies: Record<string, string> | undefined;
  let projectViews: unknown[] | undefined;
  let candidateOverride: unknown[] | null = null;
  let catalog: unknown = {};
  let state = "stopped",
    selected = false,
    deleted = false,
    checkpointRequest: {
      id: string;
      deviceId: string;
      createdAt: string;
      stage?: string;
      detail?: string;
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
        deviceCopies,
        deviceWorkspaces: { a: "E:/project/demo" },
        currentRun: "run-one",
        runs: {
          "run-one": {
            id: "run-one",
            state,
            runtime: { deviceId: "a", runtimeId: "rt-a", generation: 1 },
            copyId: "copy-a",
            failure: recoveryFailure
              ? { reason: "preparation_failed", message: recoveryFailure }
              : undefined,
          },
        },
        historyHead: {
          historyOffset: 800,
          recordCount: 8,
          chainHash: "head-8",
        },
        // Both derived fields are server hints. The explicit recovery map below is
        // what lets the UI show a known snapshot; raw checkpoint labels alone never do.
        restorable: true,
        restorableCheckpoint: "checkpoint-head",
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
            workspace: options.offlineWorkspace
              ? {
                  remote: "origin",
                  commit: "ab".repeat(20),
                  codeBytes: 1024,
                  included: ["draft.ts"],
                  excluded: ["build/"],
                }
              : undefined,
            claim: { runtime: { deviceId: "a" } },
            coversThrough: {
              historyOffset: 800,
              recordCount: 8,
              chainHash: "head-8",
            },
            recoverability: recoveryFailure ? "partial" : "verified",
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
            recoverability: recoveryFailure ? "partial" : "verified",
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
          copyId: "copy-a",
          mode: state === "running" ? "managed" : "observed",
          leaseId: "lease-one",
          epoch: 3,
          runtime: { deviceId: "a", runtimeId: "rt-a", generation: 1 },
          expiresAt: expiry,
        },
      },
      copies,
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
      "/api/hub/projects": catalog,
      "/api/auth/status": {
        mode: "hub",
        authenticated: true,
        admin: true,
        allowedRepos: ["*"],
      },
      "/api/hub/sessions": deleted
        ? []
        : (projectViews ?? [view, other, created]),
      "/api/hub/devices": {
        devices: [
          {
            id: "a",
            name: "Runner A",
            online: !options.offlineWorkspace,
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
        autoListen: Boolean(options.autoListen),
        candidates: candidateOverride ?? [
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
    if (path === "/api/hub/protocol/snapshot") {
      await route.fulfill({
        json: { replacements: replacement ? [replacement] : [] },
      });
      return;
    }
    if (path === "/api/hub/protocol/actions") {
      actions.push(route.request().postDataJSON());
      await route.fulfill({ json: {} });
      return;
    }
    if (path.endsWith("/commands")) {
      const body = route.request().postDataJSON();
      commands.push(body);
      if (commandFailure || commandFailureOnce) {
        const failure = commandFailure || commandFailureOnce;
        commandFailureOnce = "";
        await route.fulfill({ status: 409, json: { error: failure } });
        return;
      }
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
  // A stopped session starts with the merged operations row. The launch
  // settings live in a modal; open it only for specs that drive the picker so
  // the modal never blocks sidebar or status-row interactions elsewhere.
  if (options.openSettings) {
    await openMore(page);
    await page.getByTestId("hub-ops-settings").click();
    await expect(page.getByRole("combobox", { name: "执行 Runner" })).toBeVisible();
  }
  await page.waitForTimeout(700);
  return {
    counts,
    commands,
    actions,
    setCatalog: (next: unknown) => {
      catalog = next;
    },
    setProjectViews: (next: unknown[]) => {
      projectViews = next;
    },
    setCandidates: (next: unknown[]) => {
      candidateOverride = next;
    },
    setCopies: (next: typeof copies, bindings: Record<string, string>) => {
      copies = next;
      deviceCopies = bindings;
    },
    expireLease: () => {
      expiry = "2000-01-01T00:00:00Z";
    },
    setRunning: () => {
      state = "running";
    },
    failCheckpoint: () => {
      if (checkpointRequest) {
        checkpointRequest.stage = "FAILED";
        checkpointRequest.detail = "等待 Agent 回合结束及子进程静止";
      }
    },
    setPending: () => {
      state = "pending";
    },
    failRecovery: (message: string) => {
      state = "not_started";
      recoveryFailure = message;
    },
    failCommand: (message: string) => {
      commandFailure = message;
    },
    failCommandOnce: (message: string) => {
      commandFailureOnce = message;
    },
    setReplacement: (value: Record<string, unknown>) => {
      replacement = value;
    },
  };
}

/** Open the ⋯ status-row menu that now holds maintenance controls. */
async function openMore(page: Page) {
  await page.getByTestId("hub-more-actions").click();
  await expect(page.getByTestId("hub-more-menu")).toBeVisible();
}

/** Close the launch-settings modal and open the progressive-disclosure tools. */
async function openTools(page: Page) {
  const cancel = page.getByRole("button", { name: "取消", exact: true });
  if (await cancel.isVisible().catch(() => false)) await cancel.click();
  await openMore(page);
  await page.getByTestId("hub-open-tools").click();
  const dialog = page.getByRole("dialog", { name: "会话工具" });
  await expect(dialog).toBeVisible();
  return dialog;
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

test("分歧显示为原会话的检查点分支，显式创建或丢弃", async ({ page }) => {
  const f = await mount(page);
  await openTools(page);
  const views = await page.evaluate(async () =>
    (await fetch("/api/hub/sessions")).json(),
  );
  const root = views[0];
  root.branches = [
    {
      id: "branch-b",
      deviceId: "b",
      createdAt: "2026-11-06T05:00:00Z",
      head: { historyOffset: 140, recordCount: 14, chainHash: "branch" },
      base: { historyOffset: 100, recordCount: 10, chainHash: "base" },
      checkpoint: {
        coversThrough: {
          historyOffset: 140,
          recordCount: 14,
          chainHash: "branch",
        },
        recoverability: "partial",
        captureMode: "live",
        archived: false,
      },
    },
  ];
  f.setProjectViews([root]);
  await signal(page, "directory");
  const section = page.getByRole("region", { name: "检查点分支", exact: true });
  await expect(section.getByText("Runner B 的分歧")).toBeVisible();
  await expect(page.locator(".hub-session-button")).toHaveCount(1);
  await expect(section.getByText(/仅原生会话，不含工作区代码/)).toBeVisible();
  for (const [name, width] of [
    ["desktop", 1440],
    ["mobile", 390],
  ] as const) {
    await page.setViewportSize({ width, height: 960 });
    await section.scrollIntoViewIfNeeded();
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= window.innerWidth,
      ),
    ).toBe(true);
    await page.screenshot({ path: `../work/checkpoint-branches-${name}.png` });
  }
  await page.setViewportSize({ width: 1440, height: 960 });
  await section.getByRole("button", { name: "保存最新检查点" }).click();
  expect(f.commands.at(-1)).toMatchObject({
    action: "branch_checkpoint",
    branchId: "branch-b",
  });
  await section.getByRole("button", { name: "丢弃", exact: true }).click();
  await expect(section.getByText(/本地代码和原生会话文件保留/)).toBeVisible();
  await section.getByRole("button", { name: "取消", exact: true }).click();
  expect(f.commands.filter((c) => c.action === "branch_discard")).toHaveLength(
    0,
  );
  await section.getByRole("button", { name: "丢弃", exact: true }).click();
  await section.getByRole("button", { name: "确认丢弃", exact: true }).click();
  expect(f.commands.at(-1)).toMatchObject({
    action: "branch_discard",
    branchId: "branch-b",
  });
  await section.getByRole("button", { name: "创建分支会话" }).click();
  expect(f.commands.at(-1)).toMatchObject({
    action: "branch_promote",
    branchId: "branch-b",
  });
});

test("项目默认按 Runner 共享，分支无需重选目录；工作区显示所有使用者", async ({
  page,
}) => {
  const f = await mount(page);
  const list = await page.evaluate(async () =>
    (await fetch("/api/hub/sessions")).json(),
  );
  const root = list[0];
  root.state.projectId = "project-demo";
  root.state.workspaceBindings = {};
  const child = {
    ...root,
    id: "child",
    title: "分支会话",
    state: {
      ...root.state,
      lineageId: "child",
      parent: { lineageId: root.id },
      currentRun: undefined,
      runs: {},
    },
  };
  const ws = {
    id: "ws-a",
    projectId: "project-demo",
    deviceId: "a",
    path: "E:/project/demo",
    kind: "repository",
    status: "available",
    dirty: true,
    observedAt: "2026-11-06T01:00:00Z",
  };
  f.setCatalog({
    projects: {
      "project-demo": {
        id: "project-demo",
        name: "demo",
        repoKeys: [root.repoKey],
        defaults: { a: "ws-a", b: "ws-b" },
      },
    },
    workspaces: {
      "ws-a": ws,
      "ws-b": {
        ...ws,
        id: "ws-b",
        deviceId: "b",
        path: "D:/demo",
        kind: "worktree",
      },
    },
  });
  f.setProjectViews([root, child]);
  await signal(page, "directory");
  await page
    .getByRole("button", { name: "分支 · 分支会话", exact: false })
    .click();
  await openMore(page);
  await page.getByTestId("hub-ops-settings").click();
  await page.getByRole("combobox", { name: "执行 Runner" }).selectOption("a");
  await expect(
    page.getByRole("combobox", { name: "会话工作区" }),
  ).toContainText("E:/project/demo");
  await page.getByRole("button", { name: "在所选 Runner 启动" }).click();
  await expect.poll(() => f.commands.at(-1)?.workspaceMode).toBe("existing");
  expect(f.commands.at(-1)?.createWorkspace).not.toBe(true);
  root.state.runs["run-one"].state = "running";
  root.state.runs["run-one"].workspaceId = "ws-a";
  child.state.currentRun = "run-child";
  child.state.runs = {
    "run-child": {
      id: "run-child",
      state: "pending",
      workspaceId: "ws-a",
      runtime: { deviceId: "a" },
    },
  };
  f.setProjectViews([root, child]);
  await signal(page, "executions");
  await page.getByRole("button", { name: "项目概览与工作区" }).click();
  await expect(
    page.getByRole("heading", { name: "demo", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByText(
      "当前使用：Hub 验收会话（运行中）、分支 · 分支会话（等待 Runner 准备）",
    ),
  ).toBeVisible();
  await expect(page.getByText("本项目默认", { exact: true })).toHaveCount(2);
  await page.setViewportSize({ width: 390, height: 844 });
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
});

test("合并冲突不阻止运行，停机后提供冻结来源的 worktree 切换", async ({
  page,
}) => {
  const f = await mount(page, true);
  await openTools(page);
  const list = await page.evaluate(async () =>
    (await fetch("/api/hub/sessions")).json(),
  );
  const v = list[0];
  v.state.runs["run-one"].state = "running";
  v.state.runs["run-one"].integration = {
    status: "conflict",
    message: "自动合并存在冲突，可在启动的会话中处理",
    conflicts: ["app.ts"],
    at: "2026-11-06T01:00:00Z",
  };
  f.setProjectViews([v]);
  await signal(page, "executions");
  await expect(
    page.getByText("自动合并存在冲突，可在启动的会话中处理", { exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "停止运行", exact: true }),
  ).toBeEnabled();
  await expect(page.getByRole("button", { name: "解决后继续" })).toHaveCount(0);
  // The stop control lives in the merged status row, outside the tools dialog.
  await page.keyboard.press("Escape");
  await page.getByRole("button", { name: "停止运行", exact: true }).click();
  v.state.runs["run-one"].state = "stopped";
  f.setProjectViews([v]);
  await signal(page, "executions");
  await openTools(page);
  await page
    .getByRole("button", { name: "从本次来源创建独立 worktree 并启动" })
    .click();
  await expect.poll(() => f.commands.at(-1)?.sourceRunId).toBe("run-one");
  expect(f.commands.at(-1)).toMatchObject({
    action: "start",
    deviceId: "a",
    workspaceMode: "worktree",
    createWorkspace: false,
  });
});
test("本地副本只统计每个 Runner 的当前绑定，恢复替换后旧记录进入历史", async ({
  page,
}) => {
  const f = await mount(page);
  await openTools(page);
  await expect(page.getByText("本地副本（1）", { exact: true })).toBeVisible();
  await expect(page.getByText(/^副本历史/)).toHaveCount(0);
  f.setCopies(
    [
      { copyId: "copy-a", deviceId: "a", nativeKey: "A-old" },
      { copyId: "copy-a-new", deviceId: "a", nativeKey: "A-current" },
      { copyId: "copy-b", deviceId: "b", nativeKey: "B-current" },
    ],
    { a: "copy-a-new", b: "copy-b" },
  );
  await signal(page, "executions");
  const current = page
    .locator("details")
    .filter({ has: page.getByText("本地副本（2）", { exact: true }) });
  await current.locator("summary").click();
  await expect(current.locator("p")).toHaveText([
    "Runner A · A-current",
    "Runner B · B-current",
  ]);
  const history = page
    .locator("details")
    .filter({ has: page.getByText("副本历史（1）", { exact: true }) });
  await expect(history).not.toHaveAttribute("open", "");
  await history.locator("summary").click();
  await expect(
    history.getByText("Runner A · A-old", { exact: true }),
  ).toBeVisible();
  // A later restore changes identity again without increasing the current count.
  f.setCopies(
    [
      { copyId: "copy-a", deviceId: "a", nativeKey: "A-old" },
      { copyId: "copy-a-new", deviceId: "a", nativeKey: "A-previous" },
      { copyId: "copy-a-latest", deviceId: "a", nativeKey: "A-latest" },
      { copyId: "copy-b", deviceId: "b", nativeKey: "B-current" },
    ],
    { a: "copy-a-latest", b: "copy-b" },
  );
  await signal(page, "executions");
  await expect(current.locator("p")).toHaveText([
    "Runner A · A-latest",
    "Runner B · B-current",
  ]);
  await expect(page.getByText("副本历史（2）", { exact: true })).toBeVisible();
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(page.getByText("本地副本（2）", { exact: true })).toBeVisible();
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
});
test("只有手动刷新请求 Runner 扫描，SSE 和页面重载只读缓存", async ({
  page,
}) => {
  const f = await mount(page);
  expect(f.counts["/api/hub/scan"] ?? 0).toBe(0);
  await signal(page, "directory", 3);
  await page.waitForTimeout(700);
  expect(f.counts["/api/hub/scan"] ?? 0).toBe(0);
  await page
    .getByRole("button", { name: "刷新会话并扫描 Runner 新会话" })
    .click();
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
  // The Agent catalogue is read once when the page mounts; it is not polled.
  expect(f.counts["/api/status"] ?? 0).toBeLessThanOrEqual(1);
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
  // Coming back from a hidden period is a reconnect: the page re-reads every
  // resource once, without an operator-triggered refresh.
  await expect
    .poll(() => f.counts["/api/hub/sessions"])
    .toBeGreaterThanOrEqual(before["/api/hub/sessions"] + 1);
  const after = f.counts["/api/hub/sessions"];
  // A later open on the already-connected stream is not a reconnect and must
  // not trigger another full round of endpoint reads.
  await page.evaluate(() =>
    (
      window as unknown as { testStreams: EventTarget[] }
    ).testStreams[0].dispatchEvent(new Event("open")),
  );
  await page.waitForTimeout(500);
  expect(f.counts["/api/hub/sessions"]).toBe(after);
});
test("SSE 首连不重复全量刷新，断线重连才补同步一次", async ({ page }) => {
  const f = await mount(page);
  // The initial mount already loaded the session list. The first EventSource
  // "open" must not broadcast "all" and fetch the same endpoints a second time.
  expect(f.counts["/api/hub/sessions"]).toBe(1);
  const after = f.counts["/api/hub/sessions"];
  await page.evaluate(() => {
    const stream = (
      window as unknown as {
        testStreams: Array<EventTarget & { onerror?: (event: Event) => void }>;
      }
    ).testStreams[0];
    stream.onerror?.(new Event("error"));
  });
  // After the error the client reconnects and resynchronises every resource.
  await expect
    .poll(() => f.counts["/api/hub/sessions"], { timeout: 8000 })
    .toBe(after + 1);
});
test("本地候选默认按需导入和手动同步更新", async ({ page }) => {
  const f = await mount(page);
  await page
    .getByRole("button", { name: "Runner 本地会话", exact: true })
    .click();
  const before = page.locator('[data-candidate-state="new"]');
  await expect(before).toHaveCount(1);
  await expect(before.getByText("未导入", { exact: true })).toBeVisible();
  const request = page.waitForRequest(
    (r) => r.url().endsWith("/listening") && r.method() === "POST",
  );
  await page.getByRole("button", { name: "导入", exact: true }).click();
  expect((await request).postDataJSON()).toEqual({
    deviceId: "a",
    id: "candidate-one",
    selected: true,
  });
  const imported = page.locator('[data-candidate-state="listening"]');
  await expect(imported).toHaveCount(1);
  await expect(imported.getByText("已导入", { exact: true })).toBeVisible();
  await expect(imported).toContainText("已同步 12 条");
  await expect(
    imported.getByRole("button", { name: "查看会话", exact: true }),
  ).toBeVisible();
  // On-demand sync lives in the card menu when autoListen is disabled.
  await imported
    .getByRole("button", { name: "更多操作：本地候选会话", exact: true })
    .click();
  await expect(
    imported.getByRole("button", { name: "停止监听", exact: true }),
  ).toHaveCount(0);
  await imported
    .getByRole("button", { name: "同步更新", exact: true })
    .click();
  expect(f.commands.at(-1)?.action).toBe("sync");
  await imported.getByRole("button", { name: "查看会话", exact: true }).click();
  await openMore(page);
  await page.getByTestId("hub-sync-session").click();
  expect(f.commands.at(-1)?.action).toBe("sync");
});

test("本地候选显式导入和停止监听（启用 autoListen 兼容模式）", async ({
  page,
}) => {
  await mount(page, { autoListen: true });
  await page
    .getByRole("button", { name: "Runner 本地会话", exact: true })
    .click();
  const before = page.locator('[data-candidate-state="new"]');
  await expect(before).toHaveCount(1);
  await expect(before.getByText("未导入", { exact: true })).toBeVisible();
  const request = page.waitForRequest(
    (r) => r.url().endsWith("/listening") && r.method() === "POST",
  );
  await page.getByRole("button", { name: "导入并监听", exact: true }).click();
  expect((await request).postDataJSON()).toEqual({
    deviceId: "a",
    id: "candidate-one",
    selected: true,
  });
  const listening = page.locator('[data-candidate-state="listening"]');
  await expect(listening).toHaveCount(1);
  await expect(listening).toContainText("已同步 12 条");
  await expect(
    listening.getByRole("button", { name: "查看会话", exact: true }),
  ).toBeVisible();
  // Stopping lives in the row menu so the row keeps one primary action.
  await listening
    .getByRole("button", { name: "更多操作：本地候选会话", exact: true })
    .click();
  await listening
    .getByRole("button", { name: "停止监听", exact: true })
    .click();
  await expect(page.locator('[data-candidate-state="new"]')).toHaveCount(1);
});

test("候选会话按状态分段筛选，并区分已停止监听的条目", async ({ page }) => {
  const f = await mount(page, { autoListen: true });
  f.setCandidates([
    {
      id: "candidate-listening",
      deviceId: "a",
      nativeKey: "listening",
      title: "正在监听的会话",
      agent: "claude",
      cwd: "E:/a",
      selected: true,
      present: true,
      syncedRecords: 42,
      lineageId: "hub-one",
    },
    {
      id: "candidate-stopped",
      deviceId: "a",
      nativeKey: "stopped",
      title: "停止监听的会话",
      agent: "codex",
      cwd: "E:/b",
      selected: false,
      present: true,
      syncedRecords: 0,
      lineageId: "hub-two",
    },
    {
      id: "candidate-b",
      deviceId: "b",
      nativeKey: "b-new",
      title: "Runner B 的新会话",
      agent: "claude",
      cwd: "E:/c",
      selected: false,
      present: true,
      syncedRecords: 0,
    },
  ]);
  await signal(page, "directory");
  await page
    .getByRole("button", { name: "Runner 本地会话", exact: true })
    .click();
  await expect(page.getByRole("button", { name: /^全部 3$/ })).toBeVisible();
  await expect(page.getByRole("button", { name: /^监听中 1$/ })).toBeVisible();
  await expect(page.getByRole("button", { name: /^未导入 2$/ })).toBeVisible();

  const stopped = page.locator('[data-candidate-state="stopped"]');
  await expect(stopped).toHaveCount(1);
  await expect(stopped.getByText("已停止监听", { exact: true })).toBeVisible();
  await expect(
    stopped.getByRole("button", { name: "恢复监听", exact: true }),
  ).toBeVisible();

  await page.getByRole("button", { name: /^监听中 1$/ }).click();
  await expect(page.locator(".candidate-row")).toHaveCount(1);
  await expect(page.locator(".candidate-row")).toContainText("正在监听的会话");

  await page.getByRole("button", { name: /^未导入 2$/ }).click();
  await expect(page.locator(".candidate-row")).toHaveCount(2);

  // Runner filter narrows the list without changing the tab counts' meaning.
  await page
    .getByRole("combobox", { name: "按 Runner 筛选" })
    .selectOption("b");
  await expect(page.locator(".candidate-row")).toHaveCount(1);
  await expect(page.locator(".candidate-row")).toContainText(
    "Runner B 的新会话",
  );
  await expect(page.getByRole("button", { name: /^全部 1$/ })).toBeVisible();

  await page
    .getByRole("button", { name: "更多操作：Runner B 的新会话", exact: true })
    .click();
  const menu = page.locator(".candidate-menu");
  await expect(menu).toBeVisible();
  await expect(menu).toContainText("路径");
  await expect(menu).toContainText("E:/c");
  await expect(menu).toContainText("candidate-b");

  for (const [name, width] of [
    ["desktop", 1440],
    ["mobile", 390],
  ] as const) {
    await page.setViewportSize({ width, height: 960 });
    expect(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    ).toBe(true);
    await page.screenshot({ path: `../work/candidates-${name}.png` });
  }
});
test("Hub 会话按仓库分组并保留折叠和路径搜索", async ({ page }) => {
  await mount(page);
  await expect(
    page.getByRole("button", {
      name: "折叠仓库 demo",
    }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", {
      name: "折叠仓库 other",
    }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "折叠仓库 未归属会话" }),
  ).toBeVisible();
  await page.getByRole("button", { name: "折叠仓库 demo" }).click();
  await expect(
    page.getByRole("button", { name: "Hub 验收会话", exact: false }),
  ).not.toBeVisible();
  await expect(
    page.getByRole("button", { name: "另一个仓库会话", exact: false }),
  ).toBeVisible();
  await page.getByRole("button", { name: "展开仓库 demo" }).click();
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

test("同仓库跨 Runner 会话和 fork 合并，远程名称不受本地目录影响", async ({
  page,
}) => {
  const f = await mount(page);
  const session = (
    id: string,
    repoKey: string,
    deviceId: string,
    cwd: string,
    parent?: string,
  ) => ({
    id,
    title: id,
    agent: "claude",
    repoKey,
    workspace: { deviceId, cwd },
    state: {
      runs: {},
      historyHead: { recordCount: 0 },
      parent: parent ? { lineageId: parent } : undefined,
    },
    copies: [],
  });
  f.setProjectViews([
    session("A 会话", "git:github.com/acme/shared", "a", "E:/renamed-a"),
    session("B 会话", "git:github.com/acme/shared", "b", "D:/another-name"),
    session(
      "B fork",
      "git:github.com/acme/shared",
      "b",
      "D:/restored/fork-id",
      "A 会话",
    ),
    // Old local identity is linked to a canonical repository by its checkpoint.
    {
      ...session("旧导入", "local:a:legacy", "a", "E:/old-local"),
      state: {
        runs: {},
        checkpoints: {
          cp: {
            savedAt: "2026-11-06",
            workspace: { repoKey: "git:github.com/acme/shared" },
          },
        },
      },
    },
    session("旧导入 fork", "local:a:legacy", "b", "D:/fork", "旧导入"),
  ]);
  await signal(page, "directory");
  const group = page.getByRole("region", { name: "仓库 shared", exact: true });
  await expect(page.locator(".hub-project-group")).toHaveCount(1);
  await expect(group.locator(".hub-project-count")).toHaveText("5");
  await expect(
    group.getByRole("button", { name: "B fork", exact: false }),
  ).toBeVisible();
  await page.getByLabel("搜索会话").fill("Runner B");
  await expect(group.locator(".hub-project-count")).toHaveText("3");
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(
    page.getByRole("button", { name: "折叠仓库 shared", exact: true }),
  ).toBeVisible();
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
});

test("本地仓库使用原始目录名，fork 沿用名称，同名独立仓库不合并", async ({
  page,
}) => {
  const f = await mount(page);
  const session = (
    id: string,
    repoKey: string,
    deviceId: string,
    cwd: string,
    parent?: string,
  ) => ({
    id,
    title: id,
    agent: "claude",
    repoKey,
    workspace: { deviceId, cwd },
    state: { runs: {}, parent: parent ? { lineageId: parent } : undefined },
    copies: [],
  });
  f.setProjectViews([
    session(
      "fork-local",
      "local:a:aaaaaaaa1111",
      "b",
      "D:/restore/generated-id",
      "original-local",
    ),
    session("original-local", "local:a:aaaaaaaa1111", "a", "E:/project/demo"),
    session("unrelated-local", "local:b:bbbbbbbb2222", "b", "D:/project/demo"),
    session("remote-one", "git:github.com/one/same", "a", "E:/one"),
    session("remote-two", "git:github.com/two/same", "b", "D:/two"),
  ]);
  await signal(page, "directory");
  await expect(page.locator(".hub-project-group")).toHaveCount(4);
  const local = page.getByRole("region", {
    name: "仓库 demo · aaaaaaaa",
    exact: true,
  });
  await expect(local.locator(".hub-project-count")).toHaveText("2");
  await expect(
    page.getByRole("region", { name: "仓库 demo · bbbbbbbb", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("region", { name: "仓库 github.com/one/same", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("region", { name: "仓库 github.com/two/same", exact: true }),
  ).toBeVisible();
  await page.getByLabel("搜索会话").fill("fork-local");
  await expect(local.locator(".hub-project-count")).toHaveText("1");
  await expect(
    page.getByRole("button", { name: "折叠仓库 demo · aaaaaaaa", exact: true }),
  ).toBeVisible();
});

test("同名分支标明来源并排在原会话之后，可跳回来源会话", async ({ page }) => {
  const f = await mount(page);
  const root = {
    id: "family-root",
    title: "共同标题",
    agent: "claude",
    repoKey: "git:github.com/acme/demo",
    state: { runs: {}, historyHead: { recordCount: 0 } },
    copies: [],
  };
  f.setProjectViews([
    {
      ...root,
      id: "family-fork",
      state: { ...root.state, parent: { lineageId: root.id } },
    },
    root,
  ]);
  await signal(page, "directory");
  const rows = page.locator(".hub-session-button");
  await expect(rows.locator("strong")).toHaveText([
    "共同标题",
    "分支 · 共同标题",
  ]);
  await expect(rows.first()).toContainText("原会话 · 1 个分支");
  await expect(rows.nth(1)).toContainText("分支自：共同标题");
  await rows.nth(1).click();
  await expect(
    page.getByRole("heading", { name: "分支 · 共同标题", exact: true }),
  ).toBeVisible();
  await page.getByRole("button", { name: "查看来源会话", exact: true }).click();
  await expect(
    page.getByRole("heading", { name: "共同标题", exact: true }),
  ).toBeVisible();
  await page.getByLabel("搜索会话").fill("family-fork");
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText("分支自：共同标题");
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
  await openTools(page);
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
  await mount(page, { openSettings: true });
  await expect(
    page.getByText("Runner A · 已确认停止", { exact: true }),
  ).toBeVisible();
  // Lease state belongs on the session card; the detail pane no longer repeats it.
  await expect(page.getByRole("region", { name: "会话租约" })).toHaveCount(0);
  await page.getByRole("combobox", { name: "执行 Runner" }).selectOption("b");
  await page
    .getByRole("combobox", { name: "会话工作区", exact: true })
    .selectOption("manual");
  await page.getByLabel("Runner B 上的仓库绝对路径").fill("D:/repos/demo");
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
    workspacePath: "D:/repos/demo",
  });
  await expect(
    page.getByRole("button", { name: "停止运行", exact: true }),
  ).not.toBeVisible();
});
test("启动按钮旁的箭头展开菜单并可选择执行 Runner", async ({ page }) => {
  await mount(page);
  const toggle = page.getByTestId("hub-start-menu-toggle");
  await expect(toggle).toBeVisible();
  await expect(page.getByTestId("hub-start-menu")).toHaveCount(0);

  await toggle.click();
  const menu = page.getByTestId("hub-start-menu");
  await expect(menu).toBeVisible();
  await expect(menu).toContainText("Runner A");
  await expect(menu).toContainText("Runner B");
  await menu.getByRole("option", { name: /Runner B/ }).click();
  await expect(menu).toHaveCount(0);
  await expect(page.getByTestId("hub-ops-summary")).toContainText("Runner B");

  await openMore(page);
  await page.getByTestId("hub-ops-settings").click();
  await page
    .getByRole("combobox", { name: "会话工作区", exact: true })
    .selectOption("manual");
  await page.getByLabel("Runner B 上的仓库绝对路径").fill("D:/repos/demo");
  await page.getByRole("button", { name: "取消" }).click();
  const request = page.waitForRequest(
    (r) =>
      r.url().endsWith("/sessions/hub-one/commands") && r.method() === "POST",
  );
  await page.getByTestId("hub-ops-start").click();
  expect((await request).postDataJSON()).toMatchObject({
    action: "start",
    deviceId: "b",
    workspacePath: "D:/repos/demo",
  });
});

test("会话按目标设备复用目录，首次可指定已有仓库", async ({ page }) => {
  await mount(page, { openSettings: true });
  const runner = page.getByRole("combobox", { name: "执行 Runner" });
  await runner.selectOption("a");
  const workspace = page.getByRole("combobox", {
    name: "会话工作区",
    exact: true,
  });
  await expect(workspace.locator("option:checked")).toContainText(
    "E:/project/demo",
  );
  await runner.selectOption("b");
  await expect(workspace).toHaveValue("manual");
  const start = page.getByRole("button", { name: "在所选 Runner 启动" });
  await expect(start).toBeDisabled();
  await page.getByLabel("Runner B 上的仓库绝对路径").fill("D:/repos/demo");
  const req = page.waitForRequest(
    (r) => r.method() === "POST" && r.url().endsWith("/commands"),
  );
  await start.click();
  const body = (await req).postDataJSON();
  expect(body).toMatchObject({ deviceId: "b", workspacePath: "D:/repos/demo" });
  expect(body.createWorkspace).toBeUndefined();
});
test("工作区按继续/换目录分组，重复路径只显示一次", async ({ page }) => {
  await mount(page, { openSettings: true });
  await page.getByRole("combobox", { name: "执行 Runner" }).selectOption("a");
  await expect(page.getByRole("group", { name: "继续这条会话" })).toBeVisible();
  await expect(page.getByRole("group", { name: "换一个目录" })).toBeVisible();
  const selected = page.locator(".workspace-option.selected");
  await expect(selected).toContainText("原会话目录");
  await expect(selected).toContainText("推荐");
  await expect(
    page.locator(".workspace-option").filter({ hasText: "E:/project/demo" }),
  ).toHaveCount(1);
  await page
    .locator(".workspace-option")
    .filter({ hasText: "指定本地仓库" })
    .click();
  await expect(page.getByLabel("Runner A 上的仓库绝对路径")).toBeVisible();
});

test("桌面与窄屏展示 Hub 会话和租约，无横向溢出", async ({ page }) => {
  await mount(page, { openSettings: true });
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
  const f = await mount(page, { openSettings: true });
  f.setRunning();
  await signal(page, "executions");
  await expect(
    page.getByRole("button", { name: "停止运行", exact: true }),
  ).toBeVisible();
  await expect(page.getByRole("combobox", { name: "执行 Runner" })).toHaveCount(
    0,
  );
  await page.getByRole("button", { name: "终端", exact: true }).click();
  const box = await page.getByTestId("terminal-host").boundingBox();
  expect(box?.height).toBeGreaterThan(250);
});

test("观察租约紫罗兰，执行租约翠绿，到期后不显示有效租约", async ({ page }) => {
  const f = await mount(page);
  const row = page
    .locator(".hub-session-button")
    .filter({ hasText: "Hub 验收会话" });
  await expect(row).toHaveAttribute("data-lease-mode", "observed");
  await expect(row.locator(".lease-badge")).toHaveText("观察租约 · Runner A");
  await expect(row.locator(".lease-badge")).toHaveCSS(
    "color",
    "rgb(196, 181, 253)",
  );
  f.setRunning();
  await signal(page, "executions");
  await expect(row).toHaveAttribute("data-lease-mode", "managed");
  await expect(row.locator(".lease-badge")).toHaveText("执行租约 · Runner A");
  await expect(row.locator(".lease-badge")).toHaveCSS(
    "color",
    "rgb(52, 211, 153)",
  );
  await page.screenshot({ path: "../work/hub-managed-lease.png" });
  f.expireLease();
  await signal(page, "executions");
  await expect(row).toHaveAttribute("data-lease-mode", "none");
  await expect(row.locator(".lease-badge")).toHaveCount(0);
});

test("手动保存代码与会话检查点发送请求并显示等待", async ({ page }) => {
  const f = await mount(page);
  f.setRunning();
  await signal(page, "executions");
  await openMore(page);
  await page.getByTestId("hub-save-checkpoint").click();
  await expect(page.getByTestId("hub-checkpoint-status")).toContainText(
    "已请求保存",
  );
  expect(f.commands).toContainEqual(
    expect.objectContaining({ action: "checkpoint" }),
  );
  await openMore(page);
  await expect(page.getByTestId("hub-save-checkpoint")).toBeDisabled();
});

test("检查点状态来自派生证据：已验证快照、落后、部分与归档", async ({
  page,
}) => {
  await mount(page);
  await openTools(page);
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
    "可尝试恢复的检查点覆盖第 8 条记录",
  );
});

test("缺少服务端派生证据时，原始标签和可恢复标志不能显示为已验证快照", async ({
  page,
}) => {
  await mount(page, { recovery: false });
  await openTools(page);
  await page.locator(".checkpoint-list summary").click();
  await expect(page.locator(".checkpoint-summary")).toContainText(
    "可尝试恢复的检查点覆盖第 8 条记录",
  );
  await expect(
    page.locator(".checkpoint-badge").filter({ hasText: "已验证快照" }),
  ).toHaveCount(0);
  await expect(
    page.locator(".checkpoint-current").filter({ hasText: "当前已验证快照" }),
  ).toHaveCount(0);
  await expect(
    page.getByRole("region", { name: "原生检查点" }),
  ).not.toContainText("可恢复");
  await expect(
    page.locator('[data-checkpoint-id="checkpoint-head"]'),
  ).toContainText("部分证据");
});

test("历史部分证据可查看，但检查点行没有启动或交接操作", async ({ page }) => {
  await mount(page);
  await openTools(page);
  await page.locator(".checkpoint-list summary").click();
  const history = page.locator('[data-checkpoint-id="checkpoint-history"]');
  await expect(history).toContainText("部分证据");
  await expect(history.getByRole("button")).toHaveCount(0);
});

test("启动请求不提交检查点原始标签或证据字段", async ({ page }) => {
  const f = await mount(page, { openSettings: true });
  await page.getByRole("combobox", { name: "执行 Runner" }).selectOption("b");
  await page
    .getByRole("combobox", { name: "会话工作区", exact: true })
    .selectOption("manual");
  await page.getByLabel("Runner B 上的仓库绝对路径").fill("D:/repos/demo");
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
    workspacePath: "D:/repos/demo",
    workspaceMode: "existing",
  });
  await expect.poll(() => f.commands.length).toBe(1);
  expect(JSON.stringify(f.commands)).not.toMatch(
    /proofAccepted|recoverability|evidenceIds/i,
  );
});

test("观察租约手动保存原生检查点，失败后显示原因并可立即重试", async ({
  page,
}) => {
  const f = await mount(page);
  await openMore(page);
  await page.getByTestId("hub-save-checkpoint").click();
  f.failCheckpoint();
  await signal(page, "executions");
  const status = page.getByTestId("hub-checkpoint-status");
  await expect(status).toContainText("等待 Agent 回合结束及子进程静止");
  await expect(status).not.toContainText("上传");
  await openMore(page);
  await page.getByTestId("hub-save-checkpoint").click();
  await openMore(page);
  await expect(page.getByTestId("hub-save-checkpoint")).toBeDisabled();
  expect(f.commands.filter((c) => c.action === "checkpoint")).toHaveLength(2);
});

test("跨设备启动返回 recovery_confirmation_required 时仍要求人工异常恢复", async ({
  page,
}) => {
  const f = await mount(page, { openSettings: true });
  f.failCommand("recovery_confirmation_required");
  await page.getByRole("combobox", { name: "执行 Runner" }).selectOption("b");
  await page
    .getByRole("combobox", { name: "会话工作区", exact: true })
    .selectOption("manual");
  await page.getByLabel("Runner B 上的仓库绝对路径").fill("D:/repos/demo");
  await page
    .getByRole("button", { name: "在所选 Runner 启动", exact: true })
    .click();
  await expect(page.getByRole("dialog", { name: "异常恢复" })).toBeVisible();
});

test("同设备启动自动确认异常恢复并继续启动", async ({ page }) => {
  const f = await mount(page, { openSettings: true });
  f.failCommandOnce("recovery_confirmation_required");
  await page.getByRole("combobox", { name: "执行 Runner" }).selectOption("a");
  await page
    .getByRole("button", { name: "在所选 Runner 启动", exact: true })
    .click();
  await expect.poll(() => f.commands.length).toBe(2);
  expect(f.commands[0]).toMatchObject({
    action: "start",
    deviceId: "a",
    recoveryConfirmed: false,
  });
  expect(f.commands[1]).toMatchObject({
    action: "start",
    deviceId: "a",
    recoveryConfirmed: true,
  });
  await expect(page.getByRole("dialog", { name: "异常恢复" })).toHaveCount(0);
  await expect(page.getByText(/已在同一设备自动确认异常恢复/)).toBeVisible();
});

test("同设备 fenced 自动确认运行实例替换并继续启动", async ({ page }) => {
  const f = await mount(page, { openSettings: true });
  f.failCommandOnce("fenced");
  f.setReplacement({
    id: "replacement-1",
    oldRuntime: {
      deviceId: "a",
      runtimeId: "rt-old",
      generation: 9,
      machineId: "a",
    },
    newRuntime: {
      deviceId: "a",
      runtimeId: "rt-new",
      generation: 9,
      machineId: "a",
    },
    expiresAt: "2099-11-03T10:00:00Z",
    affected: [],
  });
  await page.getByRole("combobox", { name: "执行 Runner" }).selectOption("a");
  await page
    .getByRole("button", { name: "在所选 Runner 启动", exact: true })
    .click();
  await expect.poll(() => f.actions.length).toBe(1);
  expect(f.actions[0]).toMatchObject({
    action: "runtime.replacement.confirm",
    replacement: { id: "replacement-1" },
  });
  await expect.poll(() => f.commands.length).toBe(2);
  await expect(page.getByRole("dialog", { name: "运行实例替换" })).toHaveCount(
    0,
  );
  await expect(page.getByText(/自动确认同一设备的运行实例替换/)).toBeVisible();
});

for (const code of ["checkpoint_lag", "checkpoint_unverified"]) {
  test(`最新历史已有部分检查点时允许再次尝试恢复（${code}）`, async ({
    page,
  }) => {
    const f = await mount(page);
    await openTools(page);
    f.failRecovery(code);
    await signal(page, "executions");
    await expect(
      page.getByText(
        code === "checkpoint_lag"
          ? "检查点已覆盖最新历史，可以重新尝试恢复。"
          : "上次启动被旧版恢复校验阻止，可以重新尝试恢复。",
        { exact: true },
      ),
    ).toBeVisible();
    await page.locator(".checkpoint-list summary").click();
    await expect(page.locator(".checkpoint-list li").first()).toContainText(
      "当前恢复点",
    );
    await expect(page.getByText(/恢复检查点尚未覆盖云端最新历史/)).toHaveCount(
      0,
    );
    await expect(
      page.getByRole("button", { name: "从最新可恢复检查点创建分支" }),
    ).toHaveCount(0);
  });
}

test("源离线时显示已确认版本及 Git 收录范围", async ({ page }) => {
  await mount(page, { offlineWorkspace: true });
  await openTools(page);
  await expect(page.getByText(/离线后的本地修改尚无法核实/)).toBeVisible();
  await page.getByText("查看检查点（6）").click();
  await page.getByText("代码快照 abababababab").click();
  await expect(page.getByText(/纳入的新文件：draft.ts/)).toBeVisible();
  await expect(page.getByText(/Git 忽略：build\//)).toBeVisible();
});
