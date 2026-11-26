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

const syntheticPairing = "arp_synthetic_admin_drawer_pairing_test";
const syntheticToken = "art_synthetic_admin_drawer_token_test";

async function mockAdminHub(page: Page) {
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

    const clipboardWrites: string[] = [];
    Object.assign(window, { __copiedTexts: clipboardWrites });
    Object.defineProperty(navigator, "clipboard", {
      configurable: true,
      value: {
        writeText: async (text: string) => {
          clipboardWrites.push(text);
        },
      },
    });
  });

  await page.route("**/api/**", async (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname;
    let body: unknown = {};
    if (path === "/api/auth/status") {
      body = {
        mode: "hub",
        authenticated: true,
        admin: true,
        allowedRepos: ["*"],
      };
    } else if (path === "/api/hub/sessions") {
      body = [];
    } else if (path === "/api/hub/candidates") {
      body = { candidates: [] };
    } else if (path === "/api/hub/projects") {
      body = { projects: {}, workspaces: {} };
    } else if (path === "/api/hub/protocol/snapshot") {
      body = { replacements: [] };
    } else if (path === "/api/client-policy") {
      body = { remoteOnly: false };
    } else if (path === "/api/repos") {
      body = {
        repositories: [
          {
            repoKey: "git:github.com/team/alpha",
            name: "alpha",
            localOnly: false,
            sessionCount: 2,
            workspaces: [],
          },
          {
            repoKey: "git:github.com/team/beta",
            name: "beta",
            localOnly: false,
            sessionCount: 1,
            workspaces: [],
          },
        ],
      };
    } else if (path === "/api/hub/devices" && req.method() === "GET") {
      body = {
        devices: [
          {
            id: "dev-revoked",
            name: "已撤销旧机",
            status: "revoked",
            online: false,
            os: "darwin",
            arch: "arm64",
            hostname: "old-mac",
            capabilities: { agents: [] },
            revokedAt: "2026-11-10T08:00:00Z",
            allowedRepos: ["git:github.com/team/alpha"],
          },
          {
            id: "dev-offline",
            name: "离线工作站",
            status: "active",
            online: false,
            os: "linux",
            arch: "amd64",
            hostname: "linux-box",
            capabilities: {
              agents: [{ name: "claude", version: "1.0.5", available: false }],
            },
            lastSeenAt: "2026-11-20T09:30:00Z",
            allowedRepos: ["git:github.com/team/beta"],
          },
          {
            id: "dev-online",
            name: "MIBOOK",
            status: "active",
            online: true,
            runtimeId: "rt-live-01",
            os: "windows",
            arch: "amd64",
            hostname: "mibook-host",
            capabilities: {
              agents: [
                { name: "codex", version: "0.42.0", available: true },
                { name: "claude", version: "2.1.0", available: true },
              ],
            },
            lastSeenAt: "2026-11-26T03:18:10Z",
            allowedRepos: ["*"],
          },
        ],
      };
    } else if (
      path === "/api/hub/devices/pairing-tokens" &&
      req.method() === "POST"
    ) {
      const payload = req.postDataJSON();
      body = {
        token: syntheticPairing,
        deviceName: payload.deviceName || "",
        allowedRepos: payload.allowedRepos || [],
        expiresAt: "2026-11-26T03:45:00Z",
      };
    } else if (path === "/api/auth/tokens" && req.method() === "GET") {
      body = {
        tokens: [
          {
            id: "tok-active",
            label: "研发协作者",
            allowedRepos: ["git:github.com/team/alpha"],
            createdAt: "2026-11-01T02:00:00Z",
            expiresAt: "2099-01-01T00:00:00Z",
            status: "active",
          },
          {
            id: "tok-revoked",
            label: "停用令牌",
            allowedRepos: ["*"],
            createdAt: "2026-10-01T02:00:00Z",
            expiresAt: "2099-01-01T00:00:00Z",
            revokedAt: "2026-11-15T12:00:00Z",
            status: "revoked",
          },
          {
            id: "tok-expired",
            label: "历史过期令牌",
            allowedRepos: ["git:github.com/team/beta"],
            createdAt: "2025-01-01T00:00:00Z",
            expiresAt: "2025-06-01T00:00:00Z",
            status: "expired",
          },
        ],
      };
    } else if (path === "/api/auth/tokens" && req.method() === "POST") {
      const payload = req.postDataJSON();
      body = {
        id: "tok-new",
        label: payload.label,
        allowedRepos: payload.allowedRepos,
        createdAt: "2026-11-26T03:30:00Z",
        expiresAt: "2027-11-26T03:30:00Z",
        status: "active",
        token: syntheticToken,
      };
    }
    await route.fulfill({ json: body });
  });
}

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("admin-drawers-ui-");
  server = await startServer({ workspace });
});

test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

test("设备管理双栏布局、状态排序筛选、能力芯片与配对命令复制", async ({
  page,
}) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await mockAdminHub(page);
  await page.goto(server.url);

  await page.getByRole("button", { name: "设备", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "设备", exact: true });
  await expect(dialog).toBeVisible();

  // Desktop renders the list pane and form pane side by side.
  const listBox = await dialog.locator(".admin-modal-list-pane").boundingBox();
  const formBox = await dialog.locator(".admin-modal-form-pane").boundingBox();
  expect(listBox && formBox).toBeTruthy();
  expect(formBox!.x).toBeGreaterThan(listBox!.x + 100);

  // Devices are sorted online -> offline -> revoked with capability & scope chips.
  const cards = dialog.locator(".device-list > li[data-device-state]");
  await expect(cards).toHaveCount(3);
  await expect(cards.nth(0)).toContainText("MIBOOK");
  await expect(cards.nth(0)).toContainText("codex 0.42.0");
  await expect(cards.nth(0)).toContainText("全部仓库");
  await expect(cards.nth(1)).toContainText("离线工作站");
  await expect(cards.nth(1)).toContainText("claude 不可用");
  await expect(cards.nth(1)).toContainText("team/beta");
  await expect(cards.nth(2)).toContainText("已撤销旧机");

  // Status filter and search narrow the device list accurately.
  await dialog.getByRole("button", { name: /^在线 1$/ }).click();
  await expect(cards).toHaveCount(1);
  await expect(cards.nth(0)).toContainText("MIBOOK");
  await dialog.getByRole("button", { name: /^全部 3$/ }).click();
  await dialog.getByLabel("搜索设备").fill("linux-box");
  await expect(cards).toHaveCount(1);
  await expect(cards.nth(0)).toContainText("离线工作站");
  await dialog.getByLabel("清空设备搜索").click();
  await expect(cards).toHaveCount(3);

  // Create pairing code, verify explicit manual copy and placeholder command template.
  await dialog.getByLabel("设备名称").fill("测试笔记本");
  await dialog.getByRole("checkbox", { name: /alpha/ }).check();
  await dialog.getByRole("button", { name: "生成配对码" }).click();
  const reveal = dialog.getByTestId("pairing-code");
  await expect(reveal).toContainText(syntheticPairing);
  await expect(reveal).toContainText("--pair-token <配对码>");
  await expect(reveal).toContainText('--device-name "测试笔记本"');

  // Explicit manual copy only writes when clicked (never automatically on reveal).
  expect(
    await page.evaluate(
      () => (window as unknown as { __copiedTexts: string[] }).__copiedTexts,
    ),
  ).toEqual([]);
  await reveal.getByRole("button", { name: "复制配对码" }).click();
  await expect(
    reveal.getByRole("button", { name: "已复制配对码" }),
  ).toBeVisible();
  await reveal.getByRole("button", { name: "复制命令模板" }).click();
  const copied = await page.evaluate(
    () => (window as unknown as { __copiedTexts: string[] }).__copiedTexts,
  );
  expect(copied[0]).toBe(syntheticPairing);
  expect(copied[1]).toContain("--pair-token <配对码>");
  expect(copied[1]).not.toContain(syntheticPairing);

  // Mobile 390px has zero horizontal overflow.
  await page.setViewportSize({ width: 390, height: 844 });
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
});

test("访问令牌双栏布局、格式化时间、筛选搜索与手动复制", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await mockAdminHub(page);
  await page.goto(server.url);

  await page.getByRole("button", { name: "访问令牌", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "访问令牌", exact: true });
  await expect(dialog).toBeVisible();

  const listBox = await dialog.locator(".admin-modal-list-pane").boundingBox();
  const formBox = await dialog.locator(".admin-modal-form-pane").boundingBox();
  expect(listBox && formBox).toBeTruthy();
  expect(formBox!.x).toBeGreaterThan(listBox!.x + 100);

  const cards = dialog.locator(".device-list > li[data-token-state]");
  await expect(cards).toHaveCount(3);
  // Formatted dates replace raw ISO UTC strings and scopes render as readable chips.
  await expect(cards.nth(0)).toContainText("研发协作者");
  await expect(cards.nth(0)).toContainText("team/alpha");
  await expect(cards.nth(0)).not.toContainText("2026-11-01T02:00:00Z");
  await expect(cards.nth(1)).toContainText("全部仓库");

  // Status filter & search work on loaded tokens.
  await dialog.getByRole("button", { name: /^有效 1$/ }).click();
  await expect(cards).toHaveCount(1);
  await expect(cards.nth(0)).toContainText("研发协作者");
  await dialog.getByRole("button", { name: /^已过期 1$/ }).click();
  await expect(cards).toHaveCount(1);
  await expect(cards.nth(0)).toContainText("历史过期令牌");
  await dialog.getByRole("button", { name: /^全部 3$/ }).click();
  await dialog.getByLabel("搜索访问令牌").fill("停用");
  await expect(cards).toHaveCount(1);
  await dialog.getByLabel("清空令牌搜索").click();
  await expect(cards).toHaveCount(3);

  // Issue token, copy manually, and verify closing clears the one-time reveal.
  await dialog.getByLabel("令牌名称").fill("协作只读");
  await dialog.getByRole("checkbox", { name: /beta/ }).check();
  await dialog.getByRole("button", { name: "签发访问令牌" }).click();
  const reveal = dialog.getByTestId("access-token-reveal");
  await expect(reveal).toContainText(syntheticToken);
  expect(
    await page.evaluate(
      () => (window as unknown as { __copiedTexts: string[] }).__copiedTexts,
    ),
  ).toEqual([]);
  await reveal.getByRole("button", { name: "复制令牌" }).click();
  await expect(
    reveal.getByRole("button", { name: "已复制令牌" }),
  ).toBeVisible();
  expect(
    await page.evaluate(
      () => (window as unknown as { __copiedTexts: string[] }).__copiedTexts,
    ),
  ).toEqual([syntheticToken]);

  await page.setViewportSize({ width: 390, height: 844 });
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);

  await dialog.getByRole("button", { name: "关闭", exact: true }).click();
  await page.getByRole("button", { name: "访问令牌", exact: true }).click();
  await expect(page.getByTestId("access-token-reveal")).toHaveCount(0);
});
