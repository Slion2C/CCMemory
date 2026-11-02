import { test, expect } from "@playwright/test";
import path from "node:path";
import {
  base, buildServerBinary, createWorkspace, startServer, stopServer,
  removeWorkspace, type Workspace, type ServerHandle,
} from "./helpers";

let workspace: Workspace;
let server: ServerHandle;
test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-repo-view-");
  server = await startServer({ workspace });
});
test.afterAll(async () => {
  await stopServer(server);
  removeWorkspace(workspace);
});

// Browser rendering contract; actual Git/Runner/Hub synchronization is covered
// by Go's TestMultiRunnerSameRemoteMergesRepo and promotion integration tests.
test("仓库入口展示多设备路径、HEAD、状态和仅限本机，并在身份升级后归并", async ({ page }) => {
  let promoted = false;
  const remoteKey = "git:github.com/org/demo";
  const localKey = "local:device-C:directory-hash";
  const mapping = (deviceId: string, cwd: string, clean: boolean) => ({
    deviceId, deviceName: `设备 ${deviceId}`, cwd, worktreeRoot: cwd,
    online: true, headSha: "abcdef0123456789abcdef0123456789abcdef01",
    isGit: true, statusKnown: true, clean,
  });
  await page.route("**/api/sessions*", async (route) => {
    const workspaces = [mapping("A", "C:/work/demo", true), mapping("B", "/home/dev/demo", false)];
    const local = mapping("C", "D:/local/demo", true);
    const sessions = [...workspaces, local].map((w, i) => ({
      key: `device:${w.deviceId}:codex:${i}`, id: String(i), agent: "codex",
      title: `会话 ${w.deviceId}`, project: w.cwd, cwd: w.cwd,
      updated: "2026-11-01T00:00:00Z", size: 1, favorite: false, hidden: false,
      repoKey: i < 2 || promoted ? remoteKey : localKey,
      repoName: "demo", localOnly: i === 2 && !promoted,
      deviceId: w.deviceId, deviceName: w.deviceName,
    }));
    await route.fulfill({ json: { sessions, repositories: [
      { repoKey: remoteKey, name: "demo", localOnly: false, sessionCount: promoted ? 3 : 2,
        workspaces: promoted ? [...workspaces, local] : workspaces },
      ...(!promoted ? [{ repoKey: localKey, name: "demo", localOnly: true, sessionCount: 1, workspaces: [local] }] : []),
    ] } });
  });
  await page.goto(server.url);
  await expect(page.getByTestId("project-group")).toHaveCount(2);
  const remote = page.getByTestId("project-group").filter({ hasText: "设备 A" });
  await expect(remote.getByTestId("session-card")).toHaveCount(2);
  await expect(remote.getByTestId("repo-workspaces")).toContainText("C:/work/demo");
  await expect(remote.getByTestId("repo-workspaces")).toContainText("/home/dev/demo");
  await expect(remote.getByTestId("repo-workspaces")).toContainText("abcdef012345");
  await expect(remote.getByTestId("repo-workspaces")).toContainText("干净");
  await expect(remote.getByTestId("repo-workspaces")).toContainText("有未提交改动");
  await expect(page.getByTestId("repo-local-only")).toHaveText("仅限本机");
  await page.screenshot({ path: path.join(base, "work", "repo-view.png"), fullPage: true });
  promoted = true;
  await page.getByRole("button", { name: "刷新会话", exact: true }).click();
  await expect(page.getByTestId("project-group")).toHaveCount(1);
  await expect(page.getByTestId("repo-local-only")).toHaveCount(0);
  await expect(page.getByTestId("session-card")).toHaveCount(3);
});
