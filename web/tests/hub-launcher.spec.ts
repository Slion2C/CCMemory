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

let workspace: Workspace;
let server: ServerHandle | undefined;

const stopped = {
  state: "stopped",
  port: 0,
  url: "",
  dataDir: "",
  error: "",
  defaultPort: 7434,
  defaultDataDir: "D:\\agentrepo-hub",
};
const running = {
  state: "running",
  port: 7434,
  url: "http://127.0.0.1:7434",
  dataDir: "D:\\agentrepo-hub",
  error: "",
  defaultPort: 7434,
  defaultDataDir: "D:\\agentrepo-hub",
  startedAt: "2026-11-16T23:00:00Z",
};

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-hub-launcher-");
  const cwd = path.join(workspace.root, "app");
  mkdirSync(cwd, { recursive: true });
  writeCodexTranscript(
    path.join(workspace.codexHome, "sessions", "rollout-launcher.jsonl"),
    [
      {
        type: "session_meta",
        payload: { id: "11111111-1111-4111-8111-111111111111", cwd },
      },
      {
        type: "response_item",
        timestamp: "2026-11-01T10:00:00Z",
        payload: {
          type: "message",
          role: "user",
          content: [{ type: "input_text", text: "启动 Hub 测试" }],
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

test("顶栏启动 Hub：表单校验、启动、打开链接与停止", async ({ page }) => {
  let status = { ...stopped };
  await page.route("**/api/hub-launcher", async (route) => {
    if (route.request().method() === "GET") {
      await route.fulfill({ json: status });
      return;
    }
    await route.fallback();
  });
  await page.route("**/api/hub-launcher/start", async (route) => {
    status = { ...running };
    await route.fulfill({ json: status });
  });
  await page.route("**/api/hub-launcher/stop", async (route) => {
    status = { ...stopped };
    await route.fulfill({ json: status });
  });

  await page.goto(server!.url);
  const trigger = page.getByTestId("hub-launcher-open");
  await expect(trigger).toContainText("启动 Hub");
  await trigger.click();

  const dialog = page.getByTestId("hub-launcher-dialog");
  await expect(dialog).toBeVisible();
  const location = page.getByTestId("hub-launcher-location");
  await expect(location).toContainText("D:\\agentrepo-hub");
  await expect(location).toContainText("7434");
  // The remembered location is a summary; only the password is required.
  await expect(page.getByTestId("hub-launcher-port")).toHaveCount(0);
  await expect(page.getByTestId("hub-launcher-dir")).toHaveCount(0);

  await page.getByTestId("hub-launcher-password").fill("short");
  await page.getByTestId("hub-launcher-submit").click();
  await expect(page.getByTestId("hub-launcher-error")).toContainText("8");

  await page.getByTestId("hub-launcher-password").fill("password1");
  await page.getByTestId("hub-launcher-submit").click();
  await expect(page.getByTestId("hub-launcher-url")).toHaveText(
    "http://127.0.0.1:7434",
  );
  await expect(dialog.getByRole("link", { name: "打开 Hub" })).toHaveAttribute(
    "href",
    "http://127.0.0.1:7434",
  );
  await expect(trigger).toContainText("Hub 运行中");

  await page.getByTestId("hub-launcher-stop").click();
  await expect(page.getByTestId("hub-launcher-submit")).toContainText(
    "启动 Hub",
  );
  await expect(trigger).toContainText("启动 Hub");
});

test("数据目录可通过本机目录选择器填写", async ({ page }) => {
  await page.route("**/api/hub-launcher", (route) =>
    route.fulfill({ json: stopped }),
  );  await page.route("**/api/pick-directory", (route) =>
    route.request().method() === "POST"
      ? route.fulfill({ json: { id: "pick-hub", status: "pending" } })
      : route.fallback(),
  );
  await page.route("**/api/pick-directory/pick-hub", (route) =>
    route.fulfill({ json: { status: "selected", path: "D:\\picked-hub" } }),
  );

  await page.goto(server!.url);
  await page.getByTestId("hub-launcher-open").click();
  await page.getByTestId("hub-launcher-change").click();
  await page.getByTestId("hub-launcher-browse").click();
  await expect(page.getByTestId("hub-launcher-dir")).toHaveValue(
    "D:\\picked-hub",
  );
  await expect(page.getByTestId("hub-launcher-browse")).toBeEnabled();
});

test("异步到达的默认数据目录回填空输入框", async ({ page }) => {
  let release: () => void = () => {};
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  await page.route("**/api/hub-launcher", async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    await gate;
    await route.fulfill({
      json: { ...stopped, defaultDataDir: "D:\\async-default-hub" },
    });
  });

  await page.goto(server!.url);
  await page.getByTestId("hub-launcher-open").click();
  await page.getByTestId("hub-launcher-change").click();
  // The status request is still in flight: the field starts empty.
  await expect(page.getByTestId("hub-launcher-dir")).toHaveValue("");
  release();
  await expect(page.getByTestId("hub-launcher-dir")).toHaveValue(
    "D:\\async-default-hub",
  );
});

test("异步默认目录不覆盖用户已编辑的数据目录", async ({ page }) => {
  let release: () => void = () => {};
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  await page.route("**/api/hub-launcher", async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    await gate;
    await route.fulfill({
      json: { ...stopped, defaultDataDir: "D:\\async-default-hub" },
    });
  });

  await page.goto(server!.url);
  await page.getByTestId("hub-launcher-open").click();
  await page.getByTestId("hub-launcher-change").click();
  await page.getByTestId("hub-launcher-dir").fill("D:\\typed-hub");
  release();
  // Give the late status response time to render before asserting it lost.
  await page.waitForTimeout(300);
  await expect(page.getByTestId("hub-launcher-dir")).toHaveValue(
    "D:\\typed-hub",
  );
});

test("检测到外部 Hub 时确认后可以关闭", async ({ page }) => {
  let status = { ...running, external: true };
  await page.route("**/api/hub-launcher", (route) =>
    route.fulfill({ json: status }),
  );
  await page.route("**/api/hub-launcher/stop", (route) => {
    status = { ...stopped };
    return route.fulfill({ json: status });
  });
  await page.goto(server!.url);
  const trigger = page.getByTestId("hub-launcher-open");
  await expect(trigger).toContainText("Hub 运行中");
  await trigger.click();
  const dialog = page.getByTestId("hub-launcher-dialog");
  await expect(dialog).toContainText("不由当前 Local 进程启动");
  await expect(dialog.getByRole("link", { name: "打开 Hub" })).toHaveAttribute(
    "href",
    "http://127.0.0.1:7434",
  );
  await page.getByTestId("hub-launcher-stop").click();
  await expect(page.getByTestId("hub-launcher-external-confirm")).toContainText(
    "终止本机监听 7434",
  );
  await page.getByTestId("hub-launcher-stop-confirm").click();
  await expect(trigger).toContainText("启动 Hub");
});

test("启动失败显示服务端原因且保留口令输入", async ({ page }) => {
  await page.route("**/api/hub-launcher", (route) =>
    route.request().method() === "GET"
      ? route.fulfill({ json: stopped })
      : route.fallback(),
  );
  await page.route("**/api/hub-launcher/start", (route) =>
    route.fulfill({
      status: 409,
      json: { error: "端口已被占用：127.0.0.1:7434" },
    }),
  );

  await page.goto(server!.url);
  await page.getByTestId("hub-launcher-open").click();
  await page.getByTestId("hub-launcher-password").fill("password1");
  await page.getByTestId("hub-launcher-submit").click();
  await expect(page.getByTestId("hub-launcher-error")).toContainText(
    "端口已被占用",
  );
  await expect(page.getByTestId("hub-launcher-password")).toBeVisible();
  await expect(page.getByTestId("hub-launcher-location")).toBeVisible();
});

test("390px 下启动对话框无横向溢出且焦点留在对话框内", async ({ page }) => {
  await page.route("**/api/hub-launcher", (route) =>
    route.fulfill({ json: stopped }),
  );
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(server!.url);
  await page.getByTestId("hub-launcher-open").click();
  const dialog = page.getByTestId("hub-launcher-dialog");
  await expect(dialog).toBeVisible();
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth > window.innerWidth,
  );
  expect(overflow).toBe(false);
  expect(
    await page.evaluate(
      () => !!document.activeElement?.closest('[role="dialog"]'),
    ),
  ).toBe(true);
});
