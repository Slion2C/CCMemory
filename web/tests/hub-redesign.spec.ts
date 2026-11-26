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

type Fixture = {
  sessions: unknown[];
  candidates: unknown[];
  projects: unknown;
  workspaces?: unknown;
};

async function mockHub(page: Page, fixture: Fixture) {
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
  });
  await page.route("**/api/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    let body: unknown = {};
    if (path === "/api/auth/status") {
      body = {
        mode: "hub",
        authenticated: true,
        admin: true,
        allowedRepos: ["*"],
      };
    } else if (path === "/api/hub/sessions") {
      body = fixture.sessions;
    } else if (path === "/api/hub/devices") {
      body = {
        devices: [
          { id: "dev-a", name: "MIBOOK", status: "active", online: true },
        ],
      };
    } else if (path === "/api/hub/candidates") {
      body = { candidates: fixture.candidates };
    } else if (path === "/api/hub/projects") {
      body = {
        projects: fixture.projects,
        workspaces: fixture.workspaces ?? {},
      };
    } else if (path === "/api/hub/tokens") {
      body = { tokens: [] };
    } else if (path === "/api/client-policy") {
      body = { remoteOnly: false };
    }
    await route.fulfill({ json: body });
  });
}

const session = (
  id: string,
  title: string,
  opts: {
    repoKey?: string;
    projectId?: string;
    running?: boolean;
  } = {},
) => ({
  id,
  title,
  agent: "codex",
  repoKey: opts.repoKey ?? `git:github.com/acme/${id}`,
  updatedAt: "2026-11-20T10:00:00Z",
  state: {
    lineageId: id,
    projectId: opts.projectId,
    currentRun: opts.running ? "run-1" : "",
    runs: opts.running
      ? {
          "run-1": {
            id: "run-1",
            state: "running",
            runtime: { deviceId: "dev-a", runtimeId: "rt-a", generation: 1 },
            copyId: "copy-a",
          },
        }
      : {},
    historyHead: { historyOffset: 0, recordCount: 0, chainHash: "" },
    lease: undefined,
  },
  copies: [],
});

const candidate = (
  id: string,
  title: string,
  cwd: string,
  selected = false,
) => ({
  id,
  deviceId: "dev-a",
  nativeKey: id,
  repoKey: "local:dev-a:cwd",
  title,
  agent: "codex",
  cwd,
  selected,
  present: true,
  syncedRecords: selected ? 5 : 0,
  updatedAt: "2026-11-20T10:00:00Z",
});

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("hub-redesign-ui-");
  server = await startServer({ workspace });
});

test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

test("Hub 新建会话归并为单一分组，拥挤列表智能折叠并支持状态筛选", async ({
  page,
}) => {
  const projects: Record<string, unknown> = {
    "project-alpha": {
      id: "project-alpha",
      name: "alpha",
      repoKeys: ["git:github.com/acme/alpha"],
      defaults: {},
    },
    "project-beta": {
      id: "project-beta",
      name: "beta",
      repoKeys: ["git:github.com/acme/beta"],
      defaults: {},
    },
  };
  const sessions = [
    session("alpha-1", "alpha 运行会话", {
      projectId: "project-alpha",
      running: true,
    }),
    session("beta-1", "beta 会话一", { projectId: "project-beta" }),
    session("beta-2", "beta 会话二", { projectId: "project-beta" }),
  ];
  for (let i = 0; i < 12; i++) {
    const id = `hub-new-${i}`;
    projects[`ephemeral-${i}`] = {
      id: `ephemeral-${i}`,
      name: `local:hub:hub-${i}`,
      repoKeys: [`local:hub:${id}`],
      defaults: {},
    };
    sessions.push(
      session(id, `hub 会话 ${i}`, {
        repoKey: `local:hub:${id}`,
        projectId: `ephemeral-${i}`,
      }),
    );
  }
  await mockHub(page, { sessions, candidates: [], projects });
  await page.goto(server.url);

  // Twelve private Hub identities stay one group instead of twelve.
  await expect(page.locator(".hub-project-group")).toHaveCount(3);
  const hubGroup = page.getByRole("region", {
    name: "仓库 Hub 新建会话",
    exact: true,
  });
  await expect(hubGroup.locator(".hub-project-count")).toHaveText("12");
  await expect(page.getByRole("button", { name: /仅限本机/ })).toHaveCount(0);
  // A Hub-created session has no project overview page.
  await expect(
    hubGroup.getByRole("button", { name: "项目概览与工作区" }),
  ).toHaveCount(0);
  await expect(
    page
      .getByRole("region", { name: "仓库 alpha", exact: true })
      .getByRole("button", { name: "项目概览与工作区" }),
  ).toBeVisible();

  // A crowded list opens the running group and folds inactive history.
  await expect(
    page.getByRole("button", { name: "折叠仓库 alpha", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "展开仓库 beta", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "展开仓库 Hub 新建会话", exact: true }),
  ).toBeVisible();
  await expect(page.getByText("alpha 运行会话", { exact: true })).toBeVisible();
  await expect(page.getByText("beta 会话一", { exact: true })).toHaveCount(0);
  await expect(page.getByText("hub 会话 0", { exact: true })).toHaveCount(0);

  // The running filter keeps only live sessions and always shows them.
  await page.getByRole("button", { name: /^运行中 1$/ }).click();
  await expect(page.locator(".hub-project-group")).toHaveCount(1);
  await expect(page.locator(".hub-session-card")).toHaveCount(1);
  await page.getByRole("button", { name: /^全部 15$/ }).click();
  await expect(page.locator(".hub-session-card")).toHaveCount(1);

  // Bulk folding and unfolding covers every visible group.
  await page.getByRole("button", { name: "全部折叠会话分组" }).click();
  await expect(page.locator(".hub-session-card")).toHaveCount(0);
  await page.getByRole("button", { name: "全部展开会话分组" }).click();
  await expect(page.locator(".hub-session-card")).toHaveCount(15);
});

test("本地会话按目录折叠分组并使用多列卡片网格", async ({ page }) => {
  await mockHub(page, {
    sessions: [],
    projects: {},
    candidates: [
      candidate("c1", "同目录一", "E:/work/demo"),
      candidate("c2", "同目录二", "E:/work/demo", true),
      candidate("c3", "别的目录", "E:/work/other"),
      candidate(
        "c4",
        "托管副本一",
        "D:/agentrepo-runner/runner/workspaces/hub-1",
      ),
      candidate(
        "c5",
        "托管副本二",
        "D:/agentrepo-runner/runner/workspaces/hub-2",
      ),
    ],
  });
  await page.goto(server.url);
  await page
    .getByRole("button", { name: "Runner 本地会话", exact: true })
    .click();

  await expect(
    page.getByRole("button", { name: "折叠目录 demo", exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "折叠目录 other", exact: true }),
  ).toBeVisible();
  // Runner-managed directories hold Hub session copies; they start folded.
  const managed = page.getByRole("button", {
    name: "展开目录 Runner 托管工作目录",
    exact: true,
  });
  await expect(managed).toBeVisible();
  await expect(page.locator(".candidate-row")).toHaveCount(3);
  // A lone directory section spans the row instead of hugging the left edge.
  await expect(page.locator(".candidate-grid.is-single")).toHaveCount(1);

  await page.setViewportSize({ width: 1440, height: 960 });
  const columns = await page
    .locator(".candidate-grid")
    .first()
    .evaluate(
      (el) => getComputedStyle(el).gridTemplateColumns.split(" ").length,
    );
  expect(columns).toBeGreaterThanOrEqual(2);
  await page.screenshot({ path: "../work/candidates-grouped-desktop.png" });

  await managed.click();
  await expect(page.locator(".candidate-row")).toHaveCount(5);

  // A search opens the folded managed section instead of hiding the match.
  await page.getByLabel("搜索本地会话").fill("托管副本一");
  await expect(page.locator(".candidate-row")).toHaveCount(1);
  await expect(page.getByText("托管副本一", { exact: true })).toBeVisible();
  await page.getByLabel("搜索本地会话").fill("");

  // Directories fold independently: demo hides while other and the expanded
  // managed section keep their cards.
  await page
    .getByRole("button", { name: "折叠目录 demo", exact: true })
    .click();
  await expect(
    page.getByRole("button", { name: "展开目录 demo", exact: true }),
  ).toHaveAttribute("aria-expanded", "false");
  await expect(page.locator(".candidate-row")).toHaveCount(3);
  await expect(page.getByText("同目录一", { exact: true })).toHaveCount(0);
  await expect(page.getByText("别的目录", { exact: true })).toBeVisible();

  await page.setViewportSize({ width: 390, height: 844 });
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
});

test("哈希子目录聚合为单组，单会话目录合并并恢复截断标题", async ({ page }) => {
  const hex = (n: string) => n.repeat(64);
  const harnessTitle = (question: string) =>
    `{"request":"${question}","correction":"","harnessBrief":"Use a model-driven Agent loop. Int…`;
  await mockHub(page, {
    sessions: [],
    projects: {},
    candidates: [
      candidate(
        "h1",
        harnessTitle("这篇论文用了什么方法"),
        `D:/cache/local-agent/${hex("a")}`,
      ),
      candidate(
        "h2",
        harnessTitle("这篇论文讲了什么"),
        `D:/cache/local-agent/${hex("b")}`,
      ),
      candidate(
        "h3",
        harnessTitle("它里面的图1讲了什么"),
        `D:/cache/local-agent/${hex("c")}`,
      ),
      candidate("s1", "独立目录一", "E:/work/alpha"),
      candidate("s2", "独立目录二", "E:/work/beta"),
    ],
  });
  await page.goto(server.url);
  await page
    .getByRole("button", { name: "Runner 本地会话", exact: true })
    .click();

  // Three hash-per-session cache directories become one section.
  await expect(page.locator(".candidate-group")).toHaveCount(2);
  const generated = page.getByRole("region", {
    name: "目录 local-agent",
    exact: true,
  });
  await expect(generated.locator(".candidate-group-count")).toHaveText("3");
  await expect(
    page.getByRole("button", { name: /折叠目录 [0-9a-f]{16}/ }),
  ).toHaveCount(0);

  // The truncated harness JSON shows the human question instead of raw JSON.
  for (const question of [
    "这篇论文用了什么方法",
    "这篇论文讲了什么",
    "它里面的图1讲了什么",
  ])
    await expect(page.getByText(question, { exact: true })).toBeVisible();
  await expect(page.getByText(/^\{"request"/)).toHaveCount(0);

  // Several one-session directories share one multi-column grid.
  const singletons = page.getByRole("region", {
    name: "目录 其他目录（单会话）",
    exact: true,
  });
  await expect(singletons.locator(".candidate-group-count")).toHaveText("2");
  await expect(page.locator(".candidate-row")).toHaveCount(5);

  await page.setViewportSize({ width: 1440, height: 900 });
  const columns = (locator: ReturnType<typeof page.locator>) =>
    locator.evaluate(
      (el) => getComputedStyle(el).gridTemplateColumns.split(" ").length,
    );
  expect(
    await columns(generated.locator(".candidate-grid")),
  ).toBeGreaterThanOrEqual(3);
  expect(
    await columns(singletons.locator(".candidate-grid")),
  ).toBeGreaterThanOrEqual(2);
  // Opening a card menu must not stretch its row neighbour.
  expect(
    await generated
      .locator(".candidate-grid")
      .evaluate((el) => getComputedStyle(el).alignItems),
  ).toBe("start");
  await page.screenshot({ path: "../work/candidates-aggregated-desktop.png" });

  await page.setViewportSize({ width: 390, height: 844 });
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
  await page.screenshot({ path: "../work/candidates-aggregated-mobile.png" });
});

test("项目页默认隐藏空与临时占位项目并可返回卡片总览", async ({ page }) => {
  const projects = {
    "project-real": {
      id: "project-real",
      name: "demo",
      repoKeys: ["git:github.com/acme/demo"],
      defaults: {},
    },
    "project-empty": {
      id: "project-empty",
      name: "empty-dir",
      repoKeys: ["local:dev-a:abcdef12"],
      defaults: {},
    },
    "project-hub-1": {
      id: "project-hub-1",
      name: "local:hub:hub-1",
      repoKeys: ["local:hub:hub-1"],
      defaults: {},
    },
    "project-hub-2": {
      id: "project-hub-2",
      name: "local:hub:hub-2",
      repoKeys: ["local:hub:hub-2"],
      defaults: {},
    },
  };
  await mockHub(page, {
    projects,
    workspaces: {
      "ws-1": {
        id: "ws-1",
        projectId: "project-real",
        deviceId: "dev-a",
        path: "E:/work/demo",
        kind: "repository",
        status: "available",
        dirty: false,
        observedAt: "2026-11-20T10:00:00Z",
      },
    },
    candidates: [],
    sessions: [
      session("real-1", "demo 会话", {
        projectId: "project-real",
        repoKey: "git:github.com/acme/demo",
      }),
      session("hub-1", "临时会话一", {
        projectId: "project-hub-1",
        repoKey: "local:hub:hub-1",
      }),
      session("hub-2", "临时会话二", {
        projectId: "project-hub-2",
        repoKey: "local:hub:hub-2",
      }),
    ],
  });
  await page.goto(server.url);
  await page.getByRole("button", { name: "项目与工作区", exact: true }).click();

  await expect(
    page.getByRole("heading", { name: "项目与工作区" }),
  ).toBeVisible();
  await expect(page.locator(".project-card")).toHaveCount(1);
  await expect(page.locator('[data-project-kind="project"]')).toContainText(
    "demo",
  );
  await expect(
    page.getByRole("button", { name: "显示空/临时项目（3）" }),
  ).toBeVisible();

  await page.getByRole("button", { name: "显示空/临时项目（3）" }).click();
  await expect(page.locator(".project-card")).toHaveCount(4);
  await expect(page.locator('[data-project-kind="placeholder"]')).toHaveCount(
    3,
  );

  await page.locator('[data-project-kind="project"]').click();
  await expect(page.getByRole("heading", { name: "demo" })).toBeVisible();
  await page.getByRole("button", { name: "← 返回项目列表" }).click();
  await expect(page.locator(".project-card")).toHaveCount(1);

  await page.setViewportSize({ width: 390, height: 844 });
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
});
