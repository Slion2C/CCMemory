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
  writeJSONL,
  type ServerHandle,
  type Workspace,
} from "./helpers";

// Search and project grouping against synthetic native records. Three sessions
// live in three working directories whose basename is the same ("app"), so a
// grouping bug that keys on the basename would merge them.
const ids = {
  alpha: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
  beta: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
  hidden: "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
};

let server: ServerHandle | undefined;
let workspace: Workspace;
let alphaCWD = "";
let betaCWD = "";
let hiddenCWD = "";
let url = "";

function codexRecords(id: string, cwd: string, prompt: string) {
  return [
    { type: "session_meta", payload: { id, cwd } },
    {
      type: "response_item",
      timestamp: "2026-10-31T10:00:00Z",
      payload: {
        type: "message",
        role: "user",
        content: [{ type: "input_text", text: prompt }],
      },
    },
    {
      type: "response_item",
      timestamp: "2026-10-31T10:01:00Z",
      payload: {
        type: "message",
        role: "assistant",
        content: [{ type: "output_text", text: "已处理。" }],
      },
    },
  ] as Array<Record<string, unknown>>;
}

function writeClaudeTranscript(id: string, cwd: string, prompt: string) {
  const dir = path.join(workspace.claudeHome, "projects", "search-fixture");
  mkdirSync(dir, { recursive: true });
  const records = [
    {
      type: "user",
      sessionId: id,
      cwd,
      isSidechain: false,
      timestamp: "2026-10-31T10:00:00Z",
      message: { role: "user", content: [{ type: "text", text: prompt }] },
    },
    {
      type: "assistant",
      sessionId: id,
      cwd,
      isSidechain: false,
      timestamp: "2026-10-31T10:01:00Z",
      message: {
        role: "assistant",
        content: [{ type: "text", text: "Done." }],
      },
    },
  ];
  writeJSONL(path.join(dir, id + ".jsonl"), records);
}

test.describe.configure({ mode: "serial" });

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("agentrepo-search-");
  // Two different parents, identical basename: grouping must keep them apart.
  alphaCWD = path.join(workspace.root, "workspaces", "alpha", "app");
  betaCWD = path.join(workspace.root, "workspaces", "beta", "app");
  hiddenCWD = path.join(workspace.root, "workspaces", "gamma", "app");
  for (const dir of [alphaCWD, betaCWD, hiddenCWD]) {
    mkdirSync(dir, { recursive: true });
  }

  const sessionDir = path.join(
    workspace.codexHome,
    "sessions",
    "2026",
    "10",
    "31",
  );
  writeCodexTranscript(
    path.join(sessionDir, `rollout-${ids.alpha.slice(0, 8)}.jsonl`),
    codexRecords(ids.alpha, alphaCWD, "修复登录按钮"),
  );
  writeClaudeTranscript(ids.beta, betaCWD, "Fix Login Button");
  writeCodexTranscript(
    path.join(sessionDir, `rollout-${ids.hidden.slice(0, 8)}.jsonl`),
    codexRecords(ids.hidden, hiddenCWD, "隐藏的发布脚本"),
  );

  server = await startServer({ workspace });
  url = server.url;

  // Hide one session through the public API so the search-scope rule can be
  // asserted against a real hidden session instead of a mocked flag.
  const listed = (await (await fetch(url + "/api/sessions")).json()) as {
    sessions: Array<{ key: string; id: string }>;
  };
  const hidden = listed.sessions.find((session) => session.id === ids.hidden);
  if (!hidden) throw new Error("hidden fixture session was not discovered");
  const patched = await fetch(url + "/api/sessions/" + hidden.key, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ hidden: true }),
  });
  if (!patched.ok) {
    throw new Error("failed to hide fixture session: " + patched.status);
  }
});

test.afterAll(async () => {
  await stopServer(server);
  removeWorkspace(workspace);
});

test("搜索按标题、工作路径与原生 ID 命中，忽略大小写与首尾空白", async ({
  page,
  request,
}) => {
  await page.goto(url);
  await expect(page.getByTestId("session-card")).toHaveCount(2);

  const input = page.getByTestId("search-input");

  // CJK title substring.
  await input.fill("登录");
  await expect(page.getByTestId("session-card")).toHaveCount(1);
  await expect(page.getByTestId("session-title")).toHaveText("修复登录按钮");

  // Latin title, different case and surrounding spaces.
  await input.fill("  FIX login  ");
  await expect(page.getByTestId("session-card")).toHaveCount(1);
  await expect(page.getByTestId("session-title")).toHaveText(
    "Fix Login Button",
  );

  // Native working path substring, upper case.
  await input.fill("ALPHA");
  await expect(page.getByTestId("session-card")).toHaveCount(1);
  await expect(page.getByTestId("project-path")).toHaveText(alphaCWD);

  // Native session ID prefix.
  await input.fill(ids.beta.slice(0, 8).toUpperCase());
  await expect(page.getByTestId("session-card")).toHaveCount(1);
  await expect(page.getByTestId("session-id")).toHaveText(ids.beta);

  // The same filtering is exposed by the API, so it is testable without a
  // browser: title, path and ID are all server-side fields.
  const byTitle = (await (
    await request.get(url + "/api/sessions?q=" + encodeURIComponent("登录"))
  ).json()) as { sessions: Array<Record<string, unknown>> };
  expect(byTitle.sessions.map((session) => session.id)).toEqual([ids.alpha]);

  const byPath = (await (
    await request.get(url + "/api/sessions?q=" + encodeURIComponent("beta"))
  ).json()) as { sessions: Array<Record<string, unknown>> };
  expect(byPath.sessions.map((session) => session.id)).toEqual([ids.beta]);

  const byID = (await (
    await request.get(
      url + "/api/sessions?q=" + encodeURIComponent(ids.alpha.slice(-12)),
    )
  ).json()) as { sessions: Array<Record<string, unknown>> };
  expect(byID.sessions.map((session) => session.id)).toEqual([ids.alpha]);

  const blank = (await (
    await request.get(url + "/api/sessions?q=" + encodeURIComponent("   "))
  ).json()) as { sessions: Array<Record<string, unknown>> };
  // The API returns every row (hidden included); the view decides what is
  // shown, so a whitespace-only query is not a search at all.
  expect(blank.sessions).toHaveLength(3);
});

test("搜索无结果时给出空状态并回显查询，不报错", async ({ page }) => {
  await page.goto(url);
  const input = page.getByTestId("search-input");

  await input.fill("没有这个会话zzz");
  const empty = page.getByTestId("search-empty");
  await expect(empty).toBeVisible();
  await expect(empty).toContainText("没有匹配的会话");
  await expect(empty).toContainText("没有这个会话zzz");
  await expect(page.getByTestId("session-card")).toHaveCount(0);

  // A miss is an empty result, not a failure: no error banner is shown.
  await expect(page.getByRole("alert")).toHaveCount(0);
  await expect(page.locator(".banner.error")).toHaveCount(0);

  // Clearing the box restores every session in the current view.
  await page.getByTestId("search-clear").click();
  await expect(page.getByTestId("session-card")).toHaveCount(2);
});

test("同名目录按完整工作路径分成两个项目，不会合并", async ({ page }) => {
  await page.goto(url);

  const groups = page.getByTestId("project-group");
  await expect(groups).toHaveCount(2);
  expect(path.basename(alphaCWD)).toBe(path.basename(betaCWD));

  // Labels are the complete native paths, not the shared basename, and each
  // group owns exactly the session whose cwd it names.
  const headings = await page.getByTestId("project-path").allTextContents();
  expect([...headings].sort()).toEqual([alphaCWD, betaCWD].sort());
  for (const group of await groups.all()) {
    const heading = await group.getByTestId("project-path").textContent();
    await expect(group.getByTestId("session-card")).toHaveCount(1);
    await expect(group.getByTestId("session-cwd")).toHaveText(heading!);
  }

  // Selecting one project never shows the other session.
  await page.getByRole("button", { name: "筛选项目" }).click();
  const betaLabel = `${path.basename(betaCWD)} · ${path.basename(path.dirname(betaCWD))}`;
  await page
    .locator('.project-filter-popover [role="option"]')
    .filter({ hasText: betaLabel })
    .click();
  await expect(page.getByTestId("project-path")).toHaveText([betaCWD]);
  await expect(page.getByTestId("session-cwd")).toHaveText(betaCWD);

  // These fixtures have no remote; their entries remain explicitly local.
  await expect(page.getByTestId("grouping-note")).toContainText(
    "规范化 Git 远程身份",
  );
  await expect(page.getByTestId("repo-local-only")).toHaveText("仅限本机");
});

test("仅命中已隐藏会话时明确提示，并在已隐藏视图可见", async ({ page }) => {
  await page.goto(url);
  await page.getByTestId("search-input").fill("隐藏的发布脚本");

  const empty = page.getByTestId("search-empty");
  await expect(empty).toBeVisible();
  await expect(empty).toContainText("没有匹配的会话");
  await expect(empty).toContainText("隐藏");
  await expect(empty).toContainText("1 个已隐藏");
  await expect(page.getByTestId("session-card")).toHaveCount(0);

  // The hint offers the explicit next step instead of silently dropping the
  // match: the hidden view shows it and the search stays applied.
  await page.getByTestId("show-hidden-matches").click();
  await expect(page.getByTestId("session-card")).toHaveCount(1);
  await expect(page.getByTestId("session-title")).toHaveText("隐藏的发布脚本");
  await expect(page.getByTestId("session-cwd")).toHaveText(hiddenCWD);
});
