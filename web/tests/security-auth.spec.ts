import { test, expect, type Page } from "@playwright/test";
import { buildServerBinary, createWorkspace, startServer, stopServer, removeWorkspace, type Workspace, type ServerHandle } from "./helpers";

// Source-only fixtures: rebuild web/dist before running. These tests were NOT run.
// All credentials below are synthetic route data, never production credentials.
let workspace: Workspace;
let server: ServerHandle;
test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("security-auth-ui-");
  server = await startServer({ workspace });
});
test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

const repoKey = "git:github.com/team/project-a";
const rawToken = "art_synthetic_one_time_token_never_real";
const pairingCode = "arp_synthetic_one_time_pairing_never_real";
const firstToken = { id: "token-one", label: "现有令牌", allowedRepos: [repoKey], createdAt: "2026-01-01T00:00:00Z", expiresAt: "2099-01-01T00:00:00Z", status: "active" };

type FixtureOptions = {
  authenticated?: boolean;
  admin?: boolean;
  emptyRepos?: boolean;
  loginStatus?: number;
  retryAfter?: string;
  holdCreate?: Promise<void>;
  onCreateSettled?: () => void;
};
declare global {
  interface Window { __securitySources?: { closed: boolean; fail: () => void }[] }
}
async function fixture(page: Page, options: FixtureOptions = {}) {
  await page.addInitScript(() => {
    window.__securitySources = [];
    class FixtureEventSource extends EventTarget {
      closed = false;
      onerror: ((event: Event) => void) | null = null;
      constructor(_url: string) {
        super();
        window.__securitySources?.push(this);
        queueMicrotask(() => { if (!this.closed) this.dispatchEvent(new Event("open")); });
      }
      close() { this.closed = true; }
      fail() { if (!this.closed) this.onerror?.(new Event("error")); }
    }
    Object.defineProperty(window, "EventSource", { configurable: true, value: FixtureEventSource });
  });
  const state = {
    authenticated: options.authenticated ?? true,
    admin: options.admin ?? true,
    loginBodies: [] as Record<string, unknown>[],
    createBodies: [] as Record<string, unknown>[],
    pairingBodies: [] as Record<string, unknown>[],
    revokeBodies: [] as unknown[],
    listQueries: [] as string[],
    created: false,
    revoked: false,
    unauthorizedReads: false,
  };
  await page.route("**/api/**", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const path = url.pathname;
    let body: unknown = {};
    let status = 200;
    let contentType = "application/json";
    let headers: Record<string, string> = {};
    if (path === "/api/auth/status") body = { mode: "hub", authenticated: state.authenticated, admin: state.admin && state.authenticated, allowedRepos: state.admin ? ["*"] : [repoKey] };
    else if (path === "/api/auth/login") {
      state.loginBodies.push(request.postDataJSON());
      status = options.loginStatus ?? 200;
      if (status === 200) {
        state.authenticated = true;
        body = { mode: "hub", authenticated: true, admin: state.admin, allowedRepos: state.admin ? ["*"] : [repoKey] };
      } else {
        // A hostile/error server must not get its credential echo displayed.
        body = { error: "DO_NOT_DISPLAY_CREDENTIAL_ECHO:" + String(state.loginBodies.at(-1)?.token ?? state.loginBodies.at(-1)?.password) };
        if (options.retryAfter) headers = { "Retry-After": options.retryAfter };
      }
    } else if (path === "/api/auth/tokens" && request.method() === "GET") {
      state.listQueries.push(url.search);
      if (url.searchParams.get("cursor") === "page-two") body = { tokens: [{ ...firstToken, id: "token-two", label: "第二页令牌", status: "expired" }] };
      else body = { tokens: [{ ...firstToken, status: state.revoked ? "revoked" : "active" }, ...(state.created ? [{ ...firstToken, id: "created-token", label: "新令牌" }] : [])], nextCursor: "page-two" };
    } else if (path === "/api/auth/tokens" && request.method() === "POST") {
      const payload = request.postDataJSON();
      state.createBodies.push(payload);
      state.created = true;
      if (options.holdCreate) await options.holdCreate;
      try {
        await route.fulfill({ status: 200, contentType, body: JSON.stringify({ ...firstToken, id: "created-token", label: payload.label, allowedRepos: payload.allowedRepos, token: rawToken }) });
      } catch { /* aborted close is expected by the late-secret fixture */ }
      finally { options.onCreateSettled?.(); }
      return;
    } else if (path === "/api/auth/tokens/token-one/revoke") {
      state.revokeBodies.push(request.postDataJSON());
      state.revoked = true;
      body = { status: "revoked" };
    } else if (path === "/api/repos") body = { repositories: options.emptyRepos ? [] : [{ repoKey, name: "项目 A", localOnly: false, sessionCount: 1, workspaces: [] }] };
    else if (path === "/api/hub/devices/pairing-tokens") {
      const payload = request.postDataJSON();
      state.pairingBodies.push(payload);
      body = { token: pairingCode, deviceName: payload.deviceName, allowedRepos: payload.allowedRepos, expiresAt: "2099-01-01T00:00:00Z" };
    } else if (path === "/api/hub/devices") body = { devices: [] };
    else if (path === "/api/hub/protocol/snapshot") body = { states: [], copies: [], replacements: [] };
    else if (path === "/api/hub/sessions") {
      status = state.unauthorizedReads ? 401 : 200;
      body = state.unauthorizedReads ? { error: "expired" } : [];
    } else if (path === "/api/hub/candidates") body = { candidates: [] };
    else if (path === "/api/hub/projects") body = { projects: {}, workspaces: {} };
    else if (path === "/api/status") body = { mode: "hub", launches: [], warnings: [] };
    else if (path === "/api/events") { contentType = "text/event-stream"; body = ": synthetic fixture\n\n"; }
    await route.fulfill({ status, headers, contentType, body: contentType === "application/json" ? JSON.stringify(body) : String(body) });
  });
  return state;
}
async function openTokens(page: Page) {
  await page.getByRole("button", { name: "访问令牌", exact: true }).click();
  return page.getByRole("dialog", { name: "访问令牌", exact: true });
}
async function noSecretPersistence(page: Page, secret: string) {
  expect(page.url()).not.toContain(secret);
  const stored = await page.evaluate(() => ({ local: Object.values(localStorage), session: Object.values(sessionStorage) }));
  expect(JSON.stringify(stored)).not.toContain(secret);
}

test("explicit access-token login does not guess or leak credentials", async ({ page }) => {
  const state = await fixture(page, { authenticated: false, admin: false });
  await page.goto(server.url);
  const login = page.getByRole("dialog", { name: "登录 Hub" });
  await login.getByLabel("登录方式").selectOption("token");
  await login.getByLabel("访问令牌", { exact: true }).fill(rawToken);
  await login.getByRole("button", { name: "登录", exact: true }).click();
  await expect(login).toHaveCount(0);
  expect(state.loginBodies).toEqual([{ token: rawToken }]);
  await expect(page.getByRole("button", { name: "访问令牌", exact: true })).toHaveCount(0);
  await noSecretPersistence(page, rawToken);
});

test("ars-prefixed password remains password when password mode was selected", async ({ page }) => {
  const state = await fixture(page, { authenticated: false });
  await page.goto(server.url);
  const login = page.getByRole("dialog", { name: "登录 Hub" });
  await login.getByLabel("管理员口令", { exact: true }).fill("ars_synthetic_password");
  await login.getByRole("button", { name: "登录", exact: true }).click();
  await expect(login).toHaveCount(0);
  expect(state.loginBodies).toEqual([{ password: "ars_synthetic_password" }]);
});

test("legacy ars token fails normally without echoing server error or secret", async ({ page }) => {
  await fixture(page, { authenticated: false, loginStatus: 401 });
  await page.goto(server.url);
  const login = page.getByRole("dialog", { name: "登录 Hub" });
  await login.getByLabel("登录方式").selectOption("token");
  await login.getByLabel("访问令牌", { exact: true }).fill("ars_old_synthetic_session");
  await login.getByRole("button", { name: "登录", exact: true }).click();
  await expect(login.getByRole("alert")).toContainText("登录失败");
  await expect(login.getByRole("alert")).not.toContainText("DO_NOT_DISPLAY");
  await expect(login.getByRole("alert")).not.toContainText("ars_old_synthetic_session");
  await expect(login.getByLabel("访问令牌", { exact: true })).toHaveValue("");
});

for (const header of ["2", "9999999999", "Wed, 21 Oct 2099 07:28:00 GMT"]) {
  test(`429 has a bounded cooldown (${header})`, async ({ page }) => {
    await page.clock.install();
    await fixture(page, { authenticated: false, loginStatus: 429, retryAfter: header });
    await page.goto(server.url);
    const login = page.getByRole("dialog", { name: "登录 Hub" });
    await login.getByLabel("管理员口令", { exact: true }).fill("synthetic-login-secret");
    await login.getByRole("button", { name: "登录", exact: true }).click();
    await expect(login.getByRole("status")).toContainText(header === "9999999999" ? "3600" : header === "2" ? "2" : "5");
    await expect(login.getByRole("button", { name: "登录", exact: true })).toBeDisabled();
    await expect(login.getByRole("alert")).not.toContainText("DO_NOT_DISPLAY");
  });
}

test("token creation uses selected server repoKey and clears one-time reveal on close", async ({ page }) => {
  const state = await fixture(page);
  const consoleMessages: string[] = [];
  page.on("console", (message) => consoleMessages.push(message.text()));
  await page.goto(server.url);
  let panel = await openTokens(page);
  await panel.getByLabel("令牌名称").fill("团队令牌");
  await expect(panel.getByRole("button", { name: "签发访问令牌" })).toBeDisabled();
  await panel.getByRole("checkbox", { name: /项目 A/ }).check();
  await panel.getByRole("button", { name: "签发访问令牌" }).click();
  await expect(panel.getByTestId("access-token-reveal")).toContainText(rawToken);
  expect(state.createBodies).toEqual([{ label: "团队令牌", allowedRepos: [repoKey], confirmAllRepos: false }]);
  await expect(panel.getByRole("list", { name: "访问令牌列表" })).not.toContainText(rawToken);
  await panel.getByRole("button", { name: "关闭", exact: true }).click();
  panel = await openTokens(page);
  await expect(panel.getByTestId("access-token-reveal")).toHaveCount(0);
  expect(consoleMessages.join("\n")).not.toContain(rawToken);
  await noSecretPersistence(page, rawToken);
});

test("all-repository tokens require explicit mode and acknowledgement", async ({ page }) => {
  const state = await fixture(page);
  await page.goto(server.url);
  const panel = await openTokens(page);
  await panel.getByLabel("令牌名称").fill("全部仓库令牌");
  await panel.getByRole("radio", { name: "全部仓库（高权限）" }).check();
  await expect(panel.getByRole("button", { name: "签发访问令牌" })).toBeDisabled();
  expect(state.createBodies).toHaveLength(0);
  await panel.getByRole("checkbox", { name: "确认授予全部仓库访问权限" }).check();
  await panel.getByRole("button", { name: "签发访问令牌" }).click();
  await expect(panel.getByTestId("access-token-reveal")).toBeVisible();
  expect(state.createBodies[0]).toMatchObject({ allowedRepos: ["*"], confirmAllRepos: true });
});

test("device pairing has no implicit all scope and supports canonical bootstrap", async ({ page }) => {
  const state = await fixture(page, { emptyRepos: true });
  await page.goto(server.url);
  await page.getByRole("button", { name: "设备", exact: true }).click();
  const panel = page.getByRole("dialog", { name: "设备", exact: true });
  await expect(panel.getByRole("button", { name: "生成配对码" })).toBeDisabled();
  const manual = panel.getByLabel("手动规范 Git 仓库标识（可选）");
  await manual.fill("project-alias");
  await panel.getByRole("button", { name: "添加仓库标识" }).click();
  await expect(panel.getByRole("alert")).toContainText("规范标识");
  await expect(panel.getByRole("button", { name: "生成配对码" })).toBeDisabled();
  await manual.fill(repoKey);
  await panel.getByRole("button", { name: "添加仓库标识" }).click();
  await panel.getByRole("button", { name: "生成配对码" }).click();
  await expect(panel.getByTestId("pairing-code")).toContainText(pairingCode);
  expect(state.pairingBodies).toEqual([{ deviceName: "", allowedRepos: [repoKey], confirmAllRepos: false }]);
  await panel.getByRole("button", { name: "关闭", exact: true }).click();
  await page.getByRole("button", { name: "设备", exact: true }).click();
  await expect(page.getByTestId("pairing-code")).toHaveCount(0);
  await noSecretPersistence(page, pairingCode);
});

test("pairing all scope also requires a fresh acknowledgement", async ({ page }) => {
  const state = await fixture(page);
  await page.goto(server.url);
  await page.getByRole("button", { name: "设备", exact: true }).click();
  const panel = page.getByRole("dialog", { name: "设备", exact: true });
  await panel.getByRole("radio", { name: "全部仓库（高权限）" }).check();
  await expect(panel.getByRole("button", { name: "生成配对码" })).toBeDisabled();
  await panel.getByRole("checkbox", { name: "确认授予全部仓库访问权限" }).check();
  await panel.getByRole("button", { name: "生成配对码" }).click();
  await expect(panel.getByTestId("pairing-code")).toBeVisible();
  expect(state.pairingBodies[0]).toMatchObject({ allowedRepos: ["*"], confirmAllRepos: true });
  await expect(panel.getByRole("button", { name: "生成配对码" })).toBeDisabled();
});

test("token metadata pagination is explicit and revoke requires confirmation", async ({ page }) => {
  const state = await fixture(page);
  await page.goto(server.url);
  const panel = await openTokens(page);
  await expect(panel.getByText("现有令牌", { exact: true })).toBeVisible();
  expect(state.listQueries).toHaveLength(1);
  expect(new URLSearchParams(state.listQueries[0]).get("limit")).toBe("50");
  await panel.getByRole("button", { name: "加载下一页令牌" }).click();
  await expect(panel.getByText("第二页令牌", { exact: true })).toBeVisible();
  expect(state.listQueries).toHaveLength(2);
  expect(new URLSearchParams(state.listQueries[1]).get("cursor")).toBe("page-two");
  await panel.getByRole("button", { name: "撤销令牌", exact: true }).click();
  expect(state.revokeBodies).toHaveLength(0);
  await panel.getByRole("button", { name: "确认撤销令牌" }).click();
  await expect(panel.getByText("已撤销", { exact: true })).toBeVisible();
  expect(state.revokeBodies).toEqual([{}]);
});

test("closing an in-flight token request cannot restore its secret later", async ({ page }) => {
  let release!: () => void;
  const held = new Promise<void>((resolve) => { release = resolve; });
  let settled!: () => void;
  const completed = new Promise<void>((resolve) => { settled = resolve; });
  const state = await fixture(page, { holdCreate: held, onCreateSettled: settled });
  await page.goto(server.url);
  let panel = await openTokens(page);
  await panel.getByLabel("令牌名称").fill("延后响应令牌");
  await panel.getByRole("checkbox", { name: /项目 A/ }).check();
  await panel.getByRole("button", { name: "签发访问令牌" }).click();
  await expect.poll(() => state.createBodies.length).toBe(1);
  await panel.getByRole("button", { name: "关闭", exact: true }).click();
  panel = await openTokens(page);
  release();
  await completed;
  await expect(panel.getByTestId("access-token-reveal")).toHaveCount(0);
  await noSecretPersistence(page, rawToken);
});

test("stream auth loss closes the old SSE without native blind retries", async ({ page }) => {
  await page.clock.install();
  const state = await fixture(page);
  await page.goto(server.url);
  await expect(page.getByRole("button", { name: "退出", exact: true })).toBeVisible();
  const count = await page.evaluate(() => window.__securitySources?.length ?? 0);
  expect(count).toBeGreaterThan(0);
  state.authenticated = false;
  await page.evaluate(() => window.__securitySources?.at(-1)?.fail());
  await expect(page.getByRole("dialog", { name: "登录 Hub" })).toBeVisible();
  expect(await page.evaluate(() => window.__securitySources?.every((source) => source.closed))).toBe(true);
  await page.clock.fastForward(10000);
  expect(await page.evaluate(() => window.__securitySources?.length)).toBe(count);
});

test("401 clears an open credential drawer instead of retaining its secret", async ({ page }) => {
  const state = await fixture(page);
  await page.goto(server.url);
  const panel = await openTokens(page);
  await panel.getByLabel("令牌名称").fill("撤销前令牌");
  await panel.getByRole("checkbox", { name: /项目 A/ }).check();
  await panel.getByRole("button", { name: "签发访问令牌" }).click();
  await expect(panel.getByTestId("access-token-reveal")).toBeVisible();
  state.authenticated = false;
  await page.route("**/api/auth/tokens?*", (route) => route.fulfill({ status: 401, contentType: "application/json", body: JSON.stringify({ error: "revoked" }) }));
  await panel.getByRole("button", { name: "刷新列表" }).click();
  await expect(page.getByRole("dialog", { name: "登录 Hub" })).toBeVisible();
  await expect(page.getByTestId("access-token-reveal")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "访问令牌", exact: true })).toHaveCount(0);
});
