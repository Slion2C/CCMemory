import { test, expect, type Page } from "@playwright/test";
import path from "node:path";
import { buildServerBinary, createWorkspace, startServer, stopServer, removeWorkspace, type Workspace, type ServerHandle } from "./helpers";
let workspace: Workspace;
test.use({ timezoneId: "Asia/Shanghai", locale: "zh-CN" });
let server: ServerHandle;
test.beforeAll(async () => { buildServerBinary(); workspace = createWorkspace("conversation-design-"); server = await startServer({ workspace }); });
test.afterAll(async () => { if (server) await stopServer(server); if (workspace) removeWorkspace(workspace); });

async function mount(page: Page, long = false) {
  let next = false;
  const messages = [
    { role: "user", text: "<environment_context>\ncwd: /workspace/demo\nshell: powershell\n</environment_context>" },
    { role: "user", text: "把登录按钮改成圆角，运行测试，并说明结果。", timestamp: "2026-11-10T08:00:00Z" },
    { role: "tool", text: "", meta: { kind: "tool_call", callId: "patch", toolName: "apply_patch", summary: "更新登录按钮", files: [{ path: "web/src/Login.tsx", additions: 3, deletions: 1 }] } },
    { role: "tool", text: "", meta: { kind: "tool_result", callId: "patch", bodyOmitted: true } },
    { role: "tool", text: "", meta: { kind: "plan", summary: "2/2 已完成", plan: [{ step: "修改按钮样式", status: "completed" }, { step: "运行测试", status: "completed" }] } },
    { role: "assistant", text: "已完成修改。\n\n- **按钮圆角**：8px\n- **测试**：全部通过\n\n```css\nborder-radius: 8px;\n```\n\n[查看文档](https://example.com/docs)\n\n![不应自动加载](https://example.com/private-image.png)\n\n<script>window.transcriptExecuted = true</script>\n\n[危险链接](javascript:alert(1))", timestamp: "2026-11-10T08:01:00Z" },
    { role: "tool", text: "", meta: { kind: "approval_request", summary: "历史记录：确认发布命令" } },
    { role: "observer", text: "来自未知角色的记录应保持中性。" },
  ];
  if (long) for (let i = 0; i < 30; i++) messages.push({ role: i % 2 ? "assistant" : "user", text: `滚动测试消息 ${i}：${"对话内容 ".repeat(30)}` });
  await page.route("**/api/**", async (route) => {
    const url = new URL(route.request().url());
    let body: unknown = {};
    if (url.pathname === "/api/auth/status") body = { mode: "hub", authenticated: true, admin: true, allowedRepos: ["*"] };
    else if (url.pathname === "/api/hub/sessions") body = [{ id: "presentation", title: "登录界面优化", agent: "codex", repoKey: "local:presentation", copies: [], state: { lineageId: "presentation", currentRun: "run", runs: { run: { id: "run", state: "running", runtime: { deviceId: "device", runtimeId: "rt", generation: 1 }, copyId: "copy" } }, checkpoints: {}, historyHead: { recordCount: 0, historyOffset: 0, chainHash: "" } } }];
    else if (url.pathname === "/api/hub/devices") body = { devices: [{ id: "device", name: "测试 Runner", online: true }] };
    else if (url.pathname === "/api/hub/candidates") body = { candidates: [] };
    else if (url.pathname.endsWith("/conversation")) body = { authority: "history-only", items: [{ seq: 1, projection: { recordId: "initial", messages } }], oldestSeq: 1, newestSeq: 1, hasEarlier: false };
    else if (url.pathname.endsWith("/live/projection")) {
      const after = Number(url.searchParams.get("after"));
      body = { kind: "projection", authority: "history-only", items: after === 0 ? [{ seq: 1, projection: { recordId: "initial", messages } }] : next && after === 1 ? [{ seq: 2, projection: { recordId: "next", messages: [{ role: "assistant", text: "这是新同步的回复。" }] } }] : [], next: next ? 2 : 1, hasMore: false };
    }
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  });
  await page.goto(server.url);
  await page.getByRole("button", { name: /登录界面优化/ }).click();
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(page.getByTestId("hub-chat-message").first()).toBeVisible();
  return { append: () => { next = true; } };
}

test("用户与 Codex 清楚区分，空正文卡片保留，Markdown 安全且可复制", async ({ page, context }) => {
  await context.grantPermissions(["clipboard-read", "clipboard-write"]);
  await page.setViewportSize({ width: 1440, height: 1050 });
  const images: string[] = [];
  page.on("request", (request) => { if (request.url().includes("private-image.png")) images.push(request.url()); });
  await mount(page);
  const user = page.getByTestId("hub-chat-message").filter({ has: page.locator(".chat-role", { hasText: "你" }) }).first();
  const assistant = page.getByTestId("hub-chat-message").filter({ has: page.locator(".chat-role", { hasText: "Codex" }) }).first();
  await expect(user).toHaveAttribute("aria-label", "你的消息");
  await expect(user.locator("time")).toHaveText("16:00");
  await expect(user.locator("time")).toHaveAttribute("datetime", "2026-11-10T08:00:00.000Z");
  await expect(assistant).toHaveAttribute("aria-label", "Codex的消息");
  expect((await user.boundingBox())!.x).toBeGreaterThan((await assistant.boundingBox())!.x);
  await expect(page.getByTestId("chat-notice")).toContainText("系统信息");
  await expect(page.getByTestId("chat-notice").locator("pre")).not.toBeVisible();
  await page.getByTestId("chat-notice").locator("summary").click();
  await expect(page.getByTestId("chat-notice").locator("pre")).toContainText("cwd: /workspace/demo");
  await page.getByTestId("chat-notice").locator("summary").click();
  await expect(page.getByTestId("chat-execution-group").first()).not.toHaveAttribute("open", "");
  await page.getByTestId("chat-execution-group").first().locator("summary").click();
  await expect(page.getByTestId("chat-tool").first()).toContainText("apply_patch");
  await expect(page.getByTestId("chat-plan")).toContainText("运行测试");
  await expect(page.getByTestId("chat-approval")).toBeVisible();
  await expect(assistant.locator("strong").first()).toHaveText("按钮圆角");
  await expect(assistant.locator("script")).toHaveCount(0);
  await expect(assistant.locator('a[href^="javascript:"]')).toHaveCount(0);
  expect(images).toEqual([]);
  await assistant.getByRole("button", { name: "复制代码", exact: true }).click();
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toContain("border-radius: 8px;");
  const neutral = page.getByTestId("hub-chat-message").filter({ hasText: "来自未知角色" });
  await expect(neutral).toHaveClass(/neutral/);
  await page.getByTestId("hub-chat-scroll").evaluate((element) => { element.scrollTop = 0; });
  await page.screenshot({ path: path.resolve("../..", ".cache/conversation-desktop.png") });
  await page.setViewportSize({ width: 390, height: 844 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
  await page.getByTestId("hub-chat-scroll").evaluate((element) => { element.scrollTop = 0; });
  await page.screenshot({ path: path.resolve("../..", ".cache/conversation-mobile.png") });
});

test("阅读旧消息时新投影不抢滚动位置，并提示回到最新", async ({ page }) => {
  const fixture = await mount(page, true);
  const scroll = page.getByTestId("hub-chat-scroll");
  await scroll.evaluate((element) => { element.scrollTop = 0; });
  await expect(page.getByTestId("hub-chat-jump")).toBeVisible();
  fixture.append();
  await expect(page.getByTestId("hub-chat-jump")).toContainText("有新消息", { timeout: 10000 });
  expect(await scroll.evaluate((element) => element.scrollTop)).toBeLessThan(100);
  await page.getByTestId("hub-chat-jump").click();
  await expect(page.getByTestId("hub-chat-jump")).not.toBeVisible();
  await expect(page.getByTestId("hub-chat-message").last()).toContainText("这是新同步的回复");
});
