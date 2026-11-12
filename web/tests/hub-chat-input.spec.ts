import { test, expect } from "@playwright/test";
import { buildServerBinary, createWorkspace, startServer, stopServer, removeWorkspace, type Workspace, type ServerHandle } from "./helpers";

let workspace: Workspace;
let server: ServerHandle;
test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("hub-chat-input-");
  server = await startServer({ workspace });
});
test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

test("Hub 对话绑定当前运行，保留被拒草稿并去重轮询回复", async ({ page }) => {
  const inputs: Array<{ id: string; kind: string; text: string; runId: string }> = [];
  let reply = false;
  let online = true;
  await page.route("**/api/**", async (route) => {
    const url = new URL(route.request().url());
    let body: unknown = {};
    let status = 200;
    if (url.pathname === "/api/auth/status") body = { mode: "hub", authenticated: true, admin: true, allowedRepos: ["*"] };
    else if (url.pathname === "/api/hub/sessions") body = [{
      id: "hub-chat", title: "Hub chat input fixture", agent: "codex", repoKey: "local:chat", copies: [],
      state: { lineageId: "hub-chat", currentRun: "run-chat", historyHead: { recordCount: 0, historyOffset: 0, chainHash: "" },
        runs: { "run-chat": { id: "run-chat", state: "running", runtime: { deviceId: "runner-chat", runtimeId: "runtime-chat", generation: 1 }, copyId: "copy-chat" } }, checkpoints: {} },
    }];
    else if (url.pathname === "/api/hub/devices") body = { devices: [{ id: "runner-chat", name: "Chat Runner", online, runtimeId: "runtime-chat" }] };
    else if (url.pathname === "/api/hub/candidates") body = { candidates: [] };
    else if (url.pathname.endsWith("/conversation")) body = { authority: "history-only", items: [], oldestSeq: 0, newestSeq: 0, hasEarlier: false };
    else if (url.pathname.endsWith("/live/projection")) {
      const after = Number(url.searchParams.get("after"));
      body = { kind: "projection", authority: "history-only", items: reply && after < 1 ? [{ seq: 1, projection: { recordId: "reply", messages: [{ role: "assistant", text: "Runner 已收到中文指令", meta: { kind: "text" } }] } }] : [], next: reply ? Math.max(after, 1) : after, hasMore: false };
    } else if (url.pathname.endsWith("/chat-input")) {
      inputs.push(route.request().postDataJSON());
      if (inputs.length === 1) { status = 409; body = { error: "Agent 正在等待终端确认" }; }
      else { reply = true; body = { ok: true }; }
    }
    await route.fulfill({ status, contentType: "application/json", body: JSON.stringify(body) });
  });
  await page.goto(server.url);
  await page.getByRole("button", { name: /Hub chat input fixture/ }).click();
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await page.getByTestId("chat-input").fill("请运行测试，保留中文");
  await page.getByTestId("chat-send").click();
  await expect(page.getByTestId("chat-error")).toContainText("等待终端确认");
  await expect(page.getByTestId("chat-input")).toHaveValue("请运行测试，保留中文");
  await page.getByTestId("chat-send").click();
  await expect(page.getByTestId("chat-input")).toHaveValue("");
  expect(inputs).toHaveLength(2);
  expect(inputs[0].id).toBe(inputs[1].id);
  expect(inputs[1]).toMatchObject({ runId: "run-chat", kind: "prompt", text: "请运行测试，保留中文" });
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(1, { timeout: 10000 });
  await expect(page.getByTestId("hub-chat-message")).toContainText("Runner 已收到中文指令");
  await page.waitForTimeout(2200);
  await expect(page.getByTestId("hub-chat-message")).toHaveCount(1);
  await page.getByTestId("chat-interrupt").click();
  await expect.poll(() => inputs.length).toBe(3);
  expect(inputs[2]).toMatchObject({ runId: "run-chat", kind: "interrupt" });
  expect(inputs[2].id).not.toBe(inputs[1].id);
  online = false;
  await page.reload();
  await page.getByRole("button", { name: /Hub chat input fixture/ }).click();
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(page.getByTestId("chat-composer-readonly")).toContainText("Runner 当前离线");
});
