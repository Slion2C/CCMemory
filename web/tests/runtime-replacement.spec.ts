import { test, expect } from "@playwright/test";
import { buildServerBinary, createWorkspace, startServer, stopServer, removeWorkspace, type Workspace, type ServerHandle } from "./helpers";
let workspace: Workspace;
let server: ServerHandle;
test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("runtime-replacement-ui-");
  server = await startServer({ workspace });
});
test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

test("replacement with no affected runs is confirmed automatically", async ({ page }) => {
  const commands: any[] = [];
  let used = false;
  await page.route("**/api/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    let body: unknown = {};
    if (path === "/api/auth/status") body = { mode: "hub", admin: true, authenticated: true, allowedRepos: ["*"] };
    else if (path === "/api/hub/devices") body = { devices: [{ id: "a", name: "Test Runner", online: true, status: "active" }] };
    else if (path === "/api/hub/protocol/snapshot") body = { states: [], copies: [], replacements: used ? [] : [{ id: "auto-one", oldRuntime: { deviceId: "a", runtimeId: "old", generation: 2, machineId: "m" }, newRuntime: { deviceId: "a", runtimeId: "new", generation: 2, machineId: "m" }, expiresAt: "2099-01-01T00:00:00Z", affected: [] }] };
    else if (path === "/api/hub/protocol/actions") { commands.push(route.request().postDataJSON()); used = true; body = { runtime: { deviceId: "a", runtimeId: "new", generation: 3, machineId: "m" } }; }
    else if (path === "/api/hub/sessions") body = [];
    else if (path === "/api/hub/candidates") body = { candidates: [] };
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  });
  await page.goto(server.url);
  await page.getByRole("button", { name: "设备", exact: true }).click();
  const panel = page.getByRole("region", { name: "失联运行实例替换" });
  await expect(panel).toContainText("没有受影响的运行，会自动接管");
  await expect.poll(() => commands.length).toBe(1);
  await expect(panel).toHaveCount(0);
  expect(commands[0]).toMatchObject({ action: "runtime.replacement.confirm", replacement: { id: "auto-one" } });
});

for (const expired of [false, true]) {
  test(expired ? "expired runtime replacement cannot be confirmed" : "runtime replacement needs explicit tuple confirmation", async ({ page }) => {
    const oldRuntime = { deviceId: "a", runtimeId: "old-runtime", generation: 7, machineId: "machine-a" };
    const newRuntime = { deviceId: "a", runtimeId: "new-runtime", generation: 7, machineId: "machine-a" };
    let used = false;
    const commands: any[] = [];
    await page.route("**/api/**", async (route) => {
      const path = new URL(route.request().url()).pathname;
      let body: unknown = {};
      if (path === "/api/auth/status") body = { mode: "hub", admin: true, authenticated: true, allowedRepos: ["*"] };
      else if (path === "/api/hub/devices") body = { devices: [{ id: "a", name: "Test Runner", online: true, status: "active" }] };
      else if (path === "/api/hub/protocol/snapshot") body = { states: [], copies: [], replacements: used ? [] : [{ id: "challenge-one", oldRuntime, newRuntime, expiresAt: expired ? "2000-01-01T00:00:00Z" : "2099-01-01T00:00:00Z", affected: [{ lineageId: "session-a", title: "Affected task", repoKey: "git:host/team/repo", runIds: ["run-old"] }] }] };
      else if (path === "/api/hub/protocol/actions") {
        commands.push(route.request().postDataJSON());
        used = true;
        body = { runtime: { ...newRuntime, generation: 8 } };
      } else if (path === "/api/hub/sessions") body = [];
      else if (path === "/api/hub/candidates") body = { candidates: [] };
      else if (path === "/api/status") body = { mode: "hub", launches: [], warnings: [] };
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
    });
    await page.goto(server.url);
    await page.getByRole("button", { name: "设备", exact: true }).click();
    const panel = page.getByRole("region", { name: "失联运行实例替换" });
    await expect(panel).toContainText("old-runtime");
    await expect(panel).toContainText("new-runtime");
    await expect(panel).toContainText("Affected task");
    await expect(panel).toContainText("不证明旧进程已停止");
    if (expired) {
      await expect(panel).toContainText("已过期");
      await expect(panel.getByRole("button")).toHaveCount(0);
      expect(commands).toHaveLength(0);
    } else {
      const confirm = panel.getByRole("button", { name: "确认替换失联运行实例" });
      await expect(confirm).toBeDisabled();
      await panel.getByRole("checkbox").check();
      await confirm.click();
      await expect(panel).toHaveCount(0);
      expect(commands).toHaveLength(1);
      expect(commands[0]).toMatchObject({ version: 1, action: "runtime.replacement.confirm", replacement: { id: "challenge-one", oldRuntime, newRuntime } });
    }
  });
}
