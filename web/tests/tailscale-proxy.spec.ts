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

// The Windows platform layer is exercised by Go tests; these specs cover the
// dialog behaviour for the states that layer can report.

let workspace: Workspace;
let server: ServerHandle | undefined;

const stoppedHub = {
  state: "stopped",
  port: 0,
  url: "",
  dataDir: "",
  error: "",
  defaultPort: 7434,
  defaultDataDir: "D:\\agentrepo-hub",
};

const systemProxy = {
  enabled: true,
  server: "127.0.0.1:7890",
  bypass: ["localhost", "127.*"],
  owningClient: "flclash",
};

const flClashReady = {
  client: "flclash",
  name: "FlClash",
  version: "0.9.3",
  running: true,
  mode: "system-proxy",
  status: "ready",
  present: [],
  pending: ["*.ts.net"],
  revision: "6964:abc",
};

const vergeReady = {
  client: "clash-verge-rev",
  name: "Clash Verge Rev",
  version: "2.0.0",
  running: true,
  mode: "system-proxy",
  status: "manual",
  reason: "该版本（2.0.0）尚未完成实机验证，本版本不自动写入配置",
  manualSteps: [
    "在客户端「设置 → 系统代理 → 绕过」中手动加入 *.ts.net",
    "确认代理模式为系统代理而非 TUN",
  ],
  present: [],
  pending: ["*.ts.net"],
  revision: "1200:def",
};

type ProxyStatus = {
  systemProxy: typeof systemProxy;
  clients: readonly unknown[];
};

async function openLauncher(page: import("@playwright/test").Page) {
  await page.route("**/api/hub-launcher", (route) =>
    route.request().method() === "GET"
      ? route.fulfill({ json: stoppedHub })
      : route.fallback(),
  );
  await page.goto(server!.url);
  await page.getByTestId("hub-launcher-open").click();
  await expect(page.getByTestId("hub-launcher-dialog")).toBeVisible();
}

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-tailscale-proxy-");
  const cwd = path.join(workspace.root, "app");
  mkdirSync(cwd, { recursive: true });
  writeCodexTranscript(
    path.join(workspace.codexHome, "sessions", "rollout-proxy.jsonl"),
    [
      {
        type: "session_meta",
        payload: { id: "22222222-2222-4222-8222-222222222222", cwd },
      },
      {
        type: "response_item",
        timestamp: "2026-11-02T10:00:00Z",
        payload: {
          type: "message",
          role: "user",
          content: [{ type: "input_text", text: "分流面板测试" }],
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

test("单客户端：自动选中、显示待追加项并完成一键配置", async ({ page }) => {
  const status: ProxyStatus = {
    systemProxy,
    clients: [flClashReady],
  };
  let applied: { client: string; revision: string } | undefined;

  await page.route("**/api/local/tailscale-proxy", (route) =>
    route.fulfill({ json: status }),
  );
  await page.route("**/api/local/tailscale-proxy/apply", async (route) => {
    applied = route.request().postDataJSON() as {
      client: string;
      revision: string;
    };
    status.clients = [
      { ...flClashReady, present: ["*.ts.net"], pending: [] },
    ];
    await route.fulfill({
      json: {
        state: "applied",
        operationId: "op-1",
        message: "已追加 *.ts.net",
      },
    });
  });
  await page.route("**/api/local/tailscale-proxy/rollback", (route) =>
    route.fulfill({ json: { state: "restored", operationId: "op-1" } }),
  );

  await openLauncher(page);
  const panel = page.getByTestId("tailscale-proxy-panel");
  await expect(panel).toBeVisible();
  await expect(panel).toContainText("Tailscale 分流");

  const client = page.getByTestId("tailscale-proxy-client-flclash");
  await expect(client).toContainText("FlClash");
  await expect(client).toContainText("v0.9.3");
  await expect(client).toContainText("运行中");
  await expect(client).toContainText("系统代理");
  await expect(page.locator('input[name="tailscale-proxy-client"]')).toHaveCount(1);
  await expect(page.getByTestId("tailscale-proxy-pending")).toHaveText(
    "*.ts.net",
  );
  // A single detected client is selected without user input.
  await expect(
    page.locator('input[name="tailscale-proxy-client"]'),
  ).toBeChecked();

  await page.getByTestId("tailscale-proxy-apply").click();
  await expect(page.getByTestId("tailscale-proxy-result")).toContainText(
    "已追加绕过项",
  );
  expect(applied).toEqual({ client: "flclash", revision: "6964:abc" });
  await expect(page.getByTestId("tailscale-proxy-pending")).toHaveText("无");
  await expect(page.getByTestId("tailscale-proxy-apply")).toBeDisabled();
});

test("双客户端：不自动选择，只对用户选中的客户端应用", async ({ page }) => {
  const status: ProxyStatus = {
    systemProxy,
    clients: [
      { ...flClashReady, present: ["*.ts.net"], pending: [] },
      vergeReady,
    ],
  };
  let applied: { client: string; revision: string } | undefined;

  await page.route("**/api/local/tailscale-proxy", (route) =>
    route.fulfill({ json: status }),
  );
  await page.route("**/api/local/tailscale-proxy/apply", (route) => {
    applied = route.request().postDataJSON() as {
      client: string;
      revision: string;
    };
    return route.fulfill({
      json: { state: "manual", message: "该版本尚未验证" },
    });
  });

  await openLauncher(page);
  await expect(
    page.locator('input[name="tailscale-proxy-client"]'),
  ).toHaveCount(2);
  // Two clients means the user must pick one explicitly.
  await expect(
    page.locator('input[name="tailscale-proxy-client"]:checked'),
  ).toHaveCount(0);
  // The action row only renders for a selected client, so nothing is offered.
  await expect(page.getByTestId("tailscale-proxy-apply")).toHaveCount(0);

  await page.getByTestId("tailscale-proxy-client-clash-verge-rev").click();
  await expect(page.getByTestId("tailscale-proxy-manual")).toContainText(
    "尚未完成实机验证",
  );
  await expect(page.getByTestId("tailscale-proxy-manual")).toContainText(
    "*.ts.net",
  );
  // A manual client cannot be applied automatically.
  await expect(page.getByTestId("tailscale-proxy-apply")).toBeDisabled();
  expect(applied).toBeUndefined();

  await page.getByTestId("tailscale-proxy-client-flclash").click();
  await expect(page.getByTestId("tailscale-proxy-manual")).toHaveCount(0);
});

test("手动提示：TUN 模式展示客户端内的处理步骤", async ({ page }) => {
  await page.route("**/api/local/tailscale-proxy", (route) =>
    route.fulfill({
      json: {
        systemProxy,
        clients: [
          {
            ...flClashReady,
            mode: "tun",
            status: "manual",
            reason: "该客户端已启用 TUN（虚拟网卡），流量不经过系统代理绕过列表",
            manualSteps: [
              "在客户端关闭 TUN，只保留系统代理模式",
              "如必须使用 TUN，请在客户端手动排除 100.64.0.0/10 与 fd7a:115c:a1e0::/48 路由",
              "并在 DNS fake-IP 排除列表加入 +.ts.net",
            ],
          },
        ],
      },
    }),
  );

  await openLauncher(page);
  const manual = page.getByTestId("tailscale-proxy-manual");
  await expect(manual).toContainText("TUN");
  await expect(manual).toContainText("100.64.0.0/10");
  await expect(manual).toContainText("fd7a:115c:a1e0::/48");
  await expect(manual).toContainText("+.ts.net");
  await expect(page.getByTestId("tailscale-proxy-apply")).toBeDisabled();
});

test("撤销：按操作编号恢复先前绕过行为", async ({ page }) => {
  const status: ProxyStatus = {
    systemProxy,
    clients: [
      {
        ...flClashReady,
        present: ["*.ts.net"],
        pending: [],
        rollbackOperationId: "op-9",
      },
    ],
  };
  let rolled: { client: string; operationId: string } | undefined;

  await page.route("**/api/local/tailscale-proxy", (route) =>
    route.fulfill({ json: status }),
  );
  await page.route("**/api/local/tailscale-proxy/rollback", async (route) => {
    rolled = route.request().postDataJSON() as {
      client: string;
      operationId: string;
    };
    status.clients = [{ ...flClashReady, pending: ["*.ts.net"] }];
    await route.fulfill({
      json: { state: "restored", operationId: "op-9", message: "已恢复应用前的配置与代理绕过" },
    });
  });

  await openLauncher(page);
  const rollback = page.getByTestId("tailscale-proxy-rollback");
  await expect(rollback).toBeEnabled();
  await rollback.click();
  await expect(page.getByTestId("tailscale-proxy-result")).toContainText(
    "已撤销",
  );
  expect(rolled).toEqual({ client: "flclash", operationId: "op-9" });
  await expect(page.getByTestId("tailscale-proxy-pending")).toHaveText(
    "*.ts.net",
  );
});

test("未检测到客户端时给出手动处理指引", async ({ page }) => {
  await page.route("**/api/local/tailscale-proxy", (route) =>
    route.fulfill({ json: { systemProxy, clients: [] } }),
  );

  await openLauncher(page);
  const empty = page.getByTestId("tailscale-proxy-empty");
  await expect(empty).toContainText("未检测到受支持的代理客户端");
  await expect(empty).toContainText("*.ts.net");
  await expect(page.getByTestId("tailscale-proxy-apply")).toHaveCount(0);
});

test("多个客户端同时接管系统代理时拒绝自动配置", async ({ page }) => {
  await page.route("**/api/local/tailscale-proxy", (route) =>
    route.fulfill({
      json: {
        systemProxy: {
          ...systemProxy,
          conflict: "检测到多个代理客户端同时在运行，无法确定系统代理归属",
        },
        clients: [flClashReady],
      },
    }),
  );

  await openLauncher(page);
  await expect(page.getByTestId("tailscale-proxy-panel")).toContainText(
    "无法确定系统代理归属",
  );
});
