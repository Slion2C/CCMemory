import { test, expect, type Page } from "@playwright/test";
import {
  buildServerBinary,
  createWorkspace,
  removeWorkspace,
  startServer,
  stopServer,
  type ServerHandle,
  type Workspace,
} from "./helpers";

let workspace: Workspace;
let server: ServerHandle;

const view = (id: string, title: string) => ({
  id,
  title,
  agent: "codex",
  repoKey: "git:github.com/acme/demo",
  updatedAt: "2026-11-16T10:00:00Z",
  state: {
    lineageId: id,
    currentRun: "",
    runs: {},
    historyHead: { historyOffset: 0, recordCount: 0, chainHash: "" },
    lease: undefined,
  },
  copies: [],
});

const candidate = (id: string, selected: boolean) => ({
  id,
  deviceId: "dev-a",
  nativeKey: id,
  repoKey: "git:github.com/acme/demo",
  title: `本地 ${id}`,
  agent: "codex",
  cwd: "D:/project",
  selected,
  present: true,
  syncedRecords: 0,
  updatedAt: "2026-11-16T10:00:00Z",
});

type PolicyMock = {
  posts: () => number;
  isRemoteOnly: () => boolean;
};

async function mockHub(
  page: Page,
  options: {
    admin?: boolean;
    remoteOnly?: boolean;
    failPolicyWrite?: boolean;
  } = {},
): Promise<PolicyMock> {
  const admin = options.admin ?? true;
  let remoteOnly = options.remoteOnly ?? false;
  let posts = 0;
  const failPolicyWrite = options.failPolicyWrite ?? false;
  await page.addInitScript(() => {
    class FixtureEventSource extends EventTarget {
      constructor(_url: string) {
        super();
        queueMicrotask(() => this.dispatchEvent(new Event("open")));
      }
      close() {}
    }
    Object.defineProperty(window, "EventSource", {
      configurable: true,
      value: FixtureEventSource,
    });
  });
  await page.route("**/api/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    let body: unknown = {};
    if (path === "/api/auth/status") {
      body = {
        mode: "hub",
        authenticated: true,
        admin,
        allowedRepos: ["*"],
      };
    } else if (path === "/api/hub/sessions") {
      body = [view("hub-one", "会话一"), view("hub-two", "会话二")];
    } else if (path === "/api/hub/devices") {
      body = {
        devices: [
          { id: "dev-a", name: "MIBOOK", status: "active", online: true },
          { id: "dev-b", name: "OLD", status: "active", online: false },
        ],
      };
    } else if (path === "/api/hub/candidates") {
      body = {
        candidates: [
          candidate("c1", false),
          candidate("c2", false),
          candidate("c3", true),
        ],
      };
    } else if (path === "/api/hub/projects") {
      body = {
        projects: { p1: { id: "p1", name: "demo" } },
        workspaces: {},
      };
    } else if (path === "/api/hub/tokens") {
      body = { tokens: [] };
    } else if (path === "/api/client-policy") {
      if (route.request().method() === "POST") {
        posts += 1;
        if (failPolicyWrite) {
          await route.fulfill({ status: 500, json: { error: "服务器错误" } });
          return;
        }
        remoteOnly = Boolean(route.request().postDataJSON().remoteOnly);
        body = { remoteOnly };
      } else {
        // A plain GET is the read-only view of the persisted per-browser choice.
        body = { remoteOnly };
      }
    }
    await route.fulfill({ json: body });
  });
  return { posts: () => posts, isRemoteOnly: () => remoteOnly };
}

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("hub-nav-ui-");
  server = await startServer({ workspace });
});

test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

test("侧栏按会话、项目、管理分组，状态摘要与视图切换正确", async ({ page }) => {
  await mockHub(page);
  await page.goto(server.url);
  await expect(
    page.getByRole("navigation", { name: "Hub 导航" }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "设备", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "访问令牌", exact: true }),
  ).toBeVisible();

  const sessions = page.getByRole("button", { name: "全部会话", exact: true });
  const candidates = page.getByRole("button", {
    name: "Runner 本地会话",
    exact: true,
  });
  const projects = page.getByRole("button", {
    name: "项目与工作区",
    exact: true,
  });
  await expect(sessions).toHaveAttribute("aria-current", "page");
  await expect(
    page.getByRole("button", { name: "设备", exact: true }).locator(".hub-nav-badge"),
  ).toHaveText("1/2");
  await expect(candidates.locator(".hub-nav-badge")).toHaveText("2");
  await expect(page.getByTestId("hub-session-search")).toBeVisible();
  await expect(page.getByRole("button", { name: "新建会话" })).toBeVisible();

  await candidates.click();
  await expect(
    page.getByRole("heading", { name: "Runner 本地会话" }),
  ).toBeVisible();
  await expect(candidates).toHaveAttribute("aria-current", "page");
  await expect(page.getByTestId("hub-session-search")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "新建会话" })).toHaveCount(0);

  await projects.click();
  await expect(
    page.getByRole("heading", { name: "项目与工作区" }),
  ).toBeVisible();
  await expect(projects).toHaveAttribute("aria-current", "page");
  await expect(page.getByTestId("hub-session-search")).toHaveCount(0);

  await sessions.click();
  await expect(sessions).toHaveAttribute("aria-current", "page");
  await expect(page.getByTestId("hub-session-search")).toBeVisible();
  await expect(page.getByText("会话一", { exact: true })).toBeVisible();
});

test("非管理员只看到会话与项目，新建会话禁用", async ({ page }) => {
  await mockHub(page, { admin: false });
  await page.goto(server.url);
  await expect(page.getByRole("button", { name: "全部会话" })).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Runner 本地会话" }),
  ).toHaveCount(0);
  await expect(
    page.getByRole("button", { name: "设备", exact: true }),
  ).toHaveCount(0);
  await expect(
    page.getByRole("button", { name: "访问令牌", exact: true }),
  ).toHaveCount(0);
  await expect(page.getByRole("button", { name: "新建会话" })).toBeDisabled();
});

test("390px 下侧栏分组不产生横向溢出", async ({ page }) => {
  await mockHub(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(server.url);
  await expect(page.getByRole("button", { name: "全部会话" })).toBeVisible();
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth > window.innerWidth,
  );
  expect(overflow).toBe(false);
});

test("仅遥控模式开关保存到 Hub 并在刷新后保留", async ({ page }) => {
  const policy = await mockHub(page);
  await page.goto(server.url);
  const toggle = page.getByTestId("hub-remote-only-toggle");
  await expect(toggle).toHaveAttribute("aria-checked", "false");
  await expect(page.getByText("云端备份正常", { exact: true })).toBeVisible();

  await toggle.click();
  await expect(toggle).toHaveAttribute("aria-checked", "true");
  await expect(page.getByText("暂停云端备份中", { exact: true })).toBeVisible();
  expect(policy.posts()).toBe(1);
  expect(policy.isRemoteOnly()).toBe(true);

  // The preference is a Hub cookie; the browser-side mirror keeps the switch
  // showing the persisted value even though the contract has no read-only GET.
  await page.reload();
  await expect(page.getByTestId("hub-remote-only-toggle")).toHaveAttribute(
    "aria-checked",
    "true",
  );
});

test("仅遥控模式写入失败时回滚开关并提示错误", async ({ page }) => {
  const policy = await mockHub(page, { failPolicyWrite: true });
  await page.goto(server.url);
  const toggle = page.getByTestId("hub-remote-only-toggle");
  await expect(toggle).toHaveAttribute("aria-checked", "false");
  await toggle.click();
  await expect.poll(() => policy.posts()).toBe(1);
  // The optimistic switch must roll back when the Hub rejects the write.
  await expect(toggle).toHaveAttribute("aria-checked", "false");
  await expect(page.getByText(/设置未生效：/)).toBeVisible();
});
