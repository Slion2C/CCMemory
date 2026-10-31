import { test, expect } from "@playwright/test";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";

// Search and project grouping against synthetic native records. Three sessions
// live in three working directories whose basename is the same ("app"), so a
// grouping bug that keys on the basename would merge them.
const base = path.resolve("..");
const binary = path.join(
  base,
  "work",
  process.platform === "win32" ? "agentrepo-e2e.exe" : "agentrepo-e2e",
);

const ids = {
  alpha: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
  beta: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
  hidden: "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
};

let server: ChildProcess | undefined;
let root = "";
let codexHome = "";
let claudeHome = "";
let alphaCWD = "";
let betaCWD = "";
let hiddenCWD = "";
let url = "";

function writeCodexTranscript(id: string, cwd: string, prompt: string) {
  const dir = path.join(codexHome, "sessions", "2026", "10", "31");
  mkdirSync(dir, { recursive: true });
  const records = [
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
  ];
  writeFileSync(
    path.join(dir, `rollout-${id.slice(0, 8)}.jsonl`),
    records.map((record) => JSON.stringify(record)).join("\n") + "\n",
  );
}

function writeClaudeTranscript(id: string, cwd: string, prompt: string) {
  const dir = path.join(claudeHome, "projects", "search-fixture");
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
      message: { role: "assistant", content: [{ type: "text", text: "Done." }] },
    },
  ];
  writeFileSync(
    path.join(dir, id + ".jsonl"),
    records.map((record) => JSON.stringify(record)).join("\n") + "\n",
  );
}

test.describe.configure({ mode: "serial" });

test.beforeAll(async () => {
  mkdirSync(path.join(base, "work"), { recursive: true });
  execFileSync("go", ["build", "-o", binary, "./cmd/agentrepo"], {
    cwd: base,
    stdio: "inherit",
  });

  root = mkdtempSync(path.join(os.tmpdir(), "agentrepo-search-"));
  codexHome = path.join(root, "codex");
  claudeHome = path.join(root, "claude");
  const data = path.join(root, "data");
  // Two different parents, identical basename: grouping must keep them apart.
  alphaCWD = path.join(root, "workspaces", "alpha", "app");
  betaCWD = path.join(root, "workspaces", "beta", "app");
  hiddenCWD = path.join(root, "workspaces", "gamma", "app");
  for (const dir of [alphaCWD, betaCWD, hiddenCWD, claudeHome]) {
    mkdirSync(dir, { recursive: true });
  }

  writeCodexTranscript(ids.alpha, alphaCWD, "修复登录按钮");
  writeClaudeTranscript(ids.beta, betaCWD, "Fix Login Button");
  writeCodexTranscript(ids.hidden, hiddenCWD, "隐藏的发布脚本");

  server = spawn(
    binary,
    [
      "--port",
      "0",
      "--data-dir",
      data,
      // Test-only: keep any terminal this harness ever opens off the desktop.
      "--hidden-terminal",
      "--codex-home",
      codexHome,
      "--claude-home",
      claudeHome,
    ],
    { windowsHide: true, stdio: ["ignore", "pipe", "pipe"] },
  );

  let logs = "";
  server.stderr!.on("data", (chunk) => (logs += chunk.toString()));
  server.stdout!.on("data", (chunk) => (logs += chunk.toString()));
  for (let i = 0; i < 300; i++) {
    const match = logs.match(/http:\/\/127\.0\.0\.1:\d+/);
    if (match) {
      url = match[0];
      break;
    }
    if (server.exitCode !== null) {
      throw new Error("AgentRepo exited before listening:\n" + logs);
    }
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  if (!url) throw new Error("AgentRepo did not start:\n" + logs);

  // Hide one session through the public API so the search-scope rule can be
  // asserted against a real hidden session instead of a mocked flag.
  const listed = (await (
    await fetch(url + "/api/sessions")
  ).json()) as { sessions: Array<{ key: string; id: string }> };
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
  if (server && server.exitCode === null) {
    server.kill();
    await new Promise((resolve) => server!.once("exit", resolve));
  }
  if (root) rmSync(root, { recursive: true, force: true });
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
  await expect(page.getByTestId("session-title")).toHaveText("Fix Login Button");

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
  await page.getByTitle(betaCWD).click();
  await expect(page.getByTestId("project-path")).toHaveText([betaCWD]);
  await expect(page.getByTestId("session-cwd")).toHaveText(betaCWD);

  // Project grouping is local path grouping; the UI must not imply that a
  // cross-device repository identity exists.
  await expect(page.getByTestId("grouping-note")).toContainText(
    "本机原生工作路径",
  );
  await expect(page.getByTestId("grouping-note")).toContainText("不代表跨设备");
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
