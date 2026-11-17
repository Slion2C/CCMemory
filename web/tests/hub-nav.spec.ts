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

async function mockHub(page: Page, options: { admin?: boolean } = {}) {
  const admin = options.admin ?? true;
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
    }
    await route.fulfill({ json: body });
  });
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
  await expect(page.getByText("会话", { exact: true }).first()).toBeVisible();
  await expect(page.getByText("项目", { exact: true }).first()).toBeVisible();
  await expect(page.getByText("管理", { exact: true }).first()).toBeVisible();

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
  await expect(page.getByText("在线 Runner 1")).toBeVisible();
  await expect(page.getByText("待导入 2")).toBeVisible();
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
  await expect(page.getByText("管理", { exact: true })).toHaveCount(0);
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
