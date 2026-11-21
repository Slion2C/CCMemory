import { test, expect, type Page } from "@playwright/test";
import {
  buildServerBinary,
  createWorkspace,
  startServer,
  stopServer,
  removeWorkspace,
  type Workspace,
  type ServerHandle,
} from "./helpers";

// The projection tab is a read-only, history-only text view. These cases pin the
// paging contract (earliest-first, one explicit page at a time), the "append only
// after catching up" refresh rule, lineage-switch isolation, dedupe, the omitted
// placeholder and the error/empty states. Delta bodies are never requested.

let workspace: Workspace;
let server: ServerHandle;

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("live-view-ui-");
  server = await startServer({ workspace });
});

test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

type ProjectionItem = {
  seq: number;
  kind: "projection";
  copyId: string;
  batchId: string;
  authority: "history-only";
  generation: number;
  manifestSha256: string;
  projection: {
    recordId: string;
    offset: number;
    endOffset: number;
    rawHash: string;
    omitted?: boolean;
    messages: { role: string; text: string }[];
  };
};

function item(
  seq: number,
  text: string,
  extra: Partial<ProjectionItem["projection"]> = {},
): ProjectionItem {
  return {
    seq,
    kind: "projection",
    copyId: "copy-a",
    batchId: `batch-${seq}`,
    authority: "history-only",
    generation: 1,
    manifestSha256: `manifest-${seq}`,
    projection: {
      recordId: `record-${seq}`,
      offset: seq * 100,
      endOffset: seq * 100 + 100,
      rawHash: `hash-${seq}`,
      messages: [{ role: seq % 2 ? "user" : "assistant", text }],
      ...extra,
    },
  };
}

function livePage(items: ProjectionItem[], hasMore: boolean, after = 0) {
  return {
    kind: "projection",
    authority: "history-only",
    items,
    // The server keeps the request cursor on an empty page; mirror that instead
    // of fabricating next=0, which would hide a cursor regression.
    next: items.length ? items[items.length - 1].seq : after,
    hasMore,
  };
}

function sessionView(id: string, title: string) {
  return {
    id,
    title,
    agent: "codex",
    repoKey: `local:${id}`,
    copies: [],
    state: {
      lineageId: id,
      historyHead: { recordCount: 0, historyOffset: 0, chainHash: "" },
      runs: {},
      checkpoints: {},
    },
  };
}

type Mock = {
  sessions: ReturnType<typeof sessionView>[];
  // Return a page, null to fail the request, or a promise for the race test.
  projection: (lineage: string, after: number) => Promise<unknown> | unknown;
  search?: (
    lineage: string,
    query: string,
    limit: number,
  ) => Promise<unknown> | unknown;
};

async function mount(page: Page, mock: Mock) {
  const state = {
    deltaRequested: false,
    searches: [] as {
      lineage: string;
      query: string;
      limit: number;
      url: string;
    }[],
    pages: [] as { lineage: string; after: number }[],
  };
  await page.route("**/api/**", async (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    if (path === "/api/auth/status") {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          mode: "hub",
          admin: true,
          authenticated: true,
          allowedRepos: ["*"],
        }),
      });
      return;
    }
    if (path === "/api/hub/sessions") {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify(mock.sessions),
      });
      return;
    }
    if (path === "/api/hub/devices") {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ devices: [] }),
      });
      return;
    }
    if (path === "/api/hub/candidates") {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ candidates: [] }),
      });
      return;
    }
    if (path === "/api/events") {
      await route.fulfill({
        status: 200,
        contentType: "text/event-stream",
        body: "",
      });
      return;
    }
    const search = path.match(
      /^\/api\/hub\/protocol\/lineages\/([^/]+)\/live\/search$/,
    );
    if (search) {
      const lineage = decodeURIComponent(search[1]);
      const query = url.searchParams.get("q") ?? "";
      const limit = Number(url.searchParams.get("limit"));
      state.searches.push({
        lineage,
        query,
        limit,
        url: route.request().url(),
      });
      const body = mock.search
        ? await mock.search(lineage, query, limit)
        : { query, authority: "history-only", hits: [] };
      await route.fulfill({
        status: body === null ? 500 : 200,
        contentType: "application/json",
        body: JSON.stringify(body === null ? { error: "search boom" } : body),
      });
      return;
    }
    const live = path.match(
      /^\/api\/hub\/protocol\/lineages\/([^/]+)\/live\/(projection|delta)$/,
    );
    if (live) {
      const lineage = decodeURIComponent(live[1]);
      if (live[2] === "delta") {
        state.deltaRequested = true;
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify(livePage([], false, 0)),
        });
        return;
      }
      const after = Number(url.searchParams.get("after") ?? "0");
      state.pages.push({ lineage, after });
      const body = await mock.projection(lineage, after);
      if (body === null) {
        await route.fulfill({
          status: 500,
          contentType: "application/json",
          body: JSON.stringify({ error: "boom" }),
        });
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify(body),
      });
      return;
    }
    if (path.endsWith("/live-status")) {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ status: "missing" }),
      });
      return;
    }
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: "{}",
    });
  });
  await page.goto(server.url);
  return state;
}

async function openProjection(page: Page, title: RegExp) {
  await page.getByRole("button", { name: title }).click();
  await page.getByRole("button", { name: "历史", exact: true }).click();
  await page.getByTestId("history-subtab-projection").click();
  return page.getByRole("region", { name: "实时投影" });
}

test("投影按最早优先分页，并标注仅历史与免责声明", async ({ page }) => {
  const pages: Record<number, unknown> = {
    0: livePage([item(1, "第一条消息"), item(2, "第二条消息")], true),
    2: livePage([item(3, "第三条消息")], false),
  };
  const state = await mount(page, {
    sessions: [sessionView("diag", "Projection fixture")],
    projection: (_lineage, after) => pages[after] ?? livePage([], false, after),
  });
  const panel = await openProjection(page, /Projection fixture/);

  await expect(panel).toContainText("仅实时投影");
  await expect(panel).toContainText("不构成原生恢复证明");
  await expect(panel.getByTestId("live-message")).toHaveCount(2);
  await expect(panel).toContainText("第一条消息");
  await expect(panel).toContainText("第二条消息");
  await expect(panel).toContainText("按时间顺序从最早一条开始");
  await expect(panel.getByRole("button", { name: "加载更多" })).toBeVisible();
  await expect(panel.getByRole("button", { name: "刷新" })).toBeDisabled();

  await panel.getByRole("button", { name: "加载更多" }).click();
  await expect(panel.getByTestId("live-message")).toHaveCount(3);
  await expect(panel).toContainText("第三条消息");
  await expect(panel.getByRole("button", { name: "加载更多" })).toHaveCount(0);
  await expect(panel.getByRole("button", { name: "刷新" })).toBeEnabled();
  await expect(panel).toContainText("已读取到最新位置");
  expect(state.deltaRequested).toBe(false);
});

test("追到尾后刷新只追加新记录且按 seq 去重", async ({ page }) => {
  let tail: ProjectionItem[] = [];
  await mount(page, {
    sessions: [sessionView("diag", "Refresh fixture")],
    projection: (_lineage, after) =>
      after === 0
        ? livePage([item(1, "已有记录")], false, after)
        : livePage(after === 1 ? tail : [], false, after),
  });
  const panel = await openProjection(page, /Refresh fixture/);
  await expect(panel.getByTestId("live-message")).toHaveCount(1);

  // The response repeats seq 1 and adds seq 2: dedupe keeps one of each.
  tail = [item(1, "已有记录"), item(2, "新增记录")];
  await panel.getByRole("button", { name: "刷新" }).click();
  await expect(panel.getByTestId("live-message")).toHaveCount(2);
  await expect(panel).toContainText("新增记录");
  await expect(
    panel.getByTestId("live-message").filter({ hasText: "已有记录" }),
  ).toHaveCount(1);

  // A later refresh that returns the same bytes must not duplicate anything.
  await panel.getByRole("button", { name: "刷新" }).click();
  await expect(panel.getByTestId("live-message")).toHaveCount(2);
});

test("切换会话时丢弃上一个 lineage 的迟到响应", async ({ page }) => {
  await mount(page, {
    sessions: [
      sessionView("alpha", "Alpha fixture"),
      sessionView("beta", "Beta fixture"),
    ],
    projection: async (lineage, after) => {
      if (lineage === "alpha") {
        await new Promise((resolve) => setTimeout(resolve, 800));
        return livePage([item(1, "ALPHA-ONLY")], false, after);
      }
      return livePage([item(1, "BETA-ONLY")], false, after);
    },
  });

  const alphaPanel = await openProjection(page, /Alpha fixture/);
  await expect(alphaPanel).toContainText("正在读取历史投影");

  // Select beta and open its projection before alpha's delayed reply arrives.
  await page.getByRole("button", { name: /Beta fixture/ }).click();
  // Selecting a session resets the tab to the conversation; wait for that reset
  // so the next click is not undone by it.
  await expect(
    page.getByRole("button", { name: "对话", exact: true }),
  ).toHaveAttribute("aria-pressed", "true");
  await page.getByRole("button", { name: "历史", exact: true }).click();
  await page.getByTestId("history-subtab-projection").click();

  const betaPanel = page.getByRole("region", { name: "实时投影" });
  await expect(betaPanel).toContainText("BETA-ONLY");
  await page.waitForTimeout(1200);
  await expect(betaPanel).toContainText("BETA-ONLY");
  await expect(betaPanel).not.toContainText("ALPHA-ONLY");
});

test("超长记录显示占位文本而不是静默跳过", async ({ page }) => {
  await mount(page, {
    sessions: [sessionView("diag", "Omitted fixture")],
    projection: (_lineage, after) =>
      livePage([item(1, "", { omitted: true, messages: [] })], false, after),
  });
  const panel = await openProjection(page, /Omitted fixture/);
  await expect(panel.getByTestId("live-omitted")).toContainText(
    "记录过长，仅保留位置与哈希",
  );
});

test("长投影批次默认折叠，展开后显示全部消息", async ({ page }) => {
  const messages = Array.from({ length: 6 }, (_, index) => ({
    role: index % 2 ? "user" : "assistant",
    text: `折叠消息 ${index + 1}`,
  }));
  await mount(page, {
    sessions: [sessionView("fold", "Fold fixture")],
    projection: () => livePage([item(1, "", { messages })], false),
  });
  const panel = await openProjection(page, /Fold fixture/);
  const batch = panel.getByTestId("live-batch");
  await expect(batch).toBeVisible();
  await expect(batch).not.toHaveAttribute("open", "");
  await expect(batch).toContainText("展开 6 条消息");
  await expect(panel.getByText("折叠消息 6")).not.toBeVisible();

  await batch.locator("summary").click();
  await expect(panel.getByText("折叠消息 6")).toBeVisible();
});

test("无正文投影默认隐藏并说明记录类型", async ({ page }) => {
  await mount(page, {
    sessions: [sessionView("empty", "Empty fixture")],
    projection: () =>
      livePage([item(1, "", { messages: [] }), item(2, "有正文记录")], false),
  });
  const panel = await openProjection(page, /Empty fixture/);
  await expect(panel.getByTestId("live-message")).toHaveCount(1);
  await expect(panel).toContainText("1 条有正文，1 条无正文");
  await panel.getByTestId("live-empty-toggle").click();
  await expect(panel.getByTestId("live-message")).toHaveCount(2);
  await expect(panel).toContainText("会话元数据、上下文切换或工具结构");
});

test("读取失败给出错误状态", async ({ page }) => {
  await mount(page, {
    sessions: [sessionView("diag", "Error fixture")],
    projection: () => null,
  });
  const panel = await openProjection(page, /Error fixture/);
  await expect(panel.getByRole("alert")).toContainText("无法读取历史投影");
});

test("没有投影时给出空状态", async ({ page }) => {
  await mount(page, {
    sessions: [sessionView("diag", "Empty fixture")],
    projection: (_lineage, after) => livePage([], false, after),
  });
  const panel = await openProjection(page, /Empty fixture/);
  await expect(panel).toContainText("暂无历史投影内容");
  await expect(panel.getByTestId("live-message")).toHaveCount(0);
});

test("投影搜索编码查询、限制命中，且不改变顺序分页游标", async ({ page }) => {
  const query = "构建 & 路径/a?b=# +";
  const state = await mount(page, {
    sessions: [sessionView("diag", "Search fixture")],
    projection: (_lineage, after) =>
      after === 0
        ? livePage([item(1, "顺序一"), item(2, "顺序二")], true)
        : after === 2
          ? livePage([item(3, "顺序三")], false)
          : livePage([], false, after),
    search: (_lineage, q) => ({
      query: q,
      authority: "history-only",
      hits: [item(99, "独立搜索命中")],
    }),
  });
  const panel = await openProjection(page, /Search fixture/);
  await expect(panel.getByTestId("live-message")).toHaveCount(2);
  await panel.getByRole("searchbox", { name: "搜索投影正文" }).fill(query);
  await panel.getByRole("button", { name: "搜索", exact: true }).click();
  const results = panel.getByRole("region", { name: "投影搜索结果" });
  await expect(results.getByTestId("live-search-hit")).toHaveCount(1);
  await expect(results).toContainText("仅实时投影");
  await expect(results).toContainText("最多返回 32 条");
  await expect(results).toContainText("不表示全会话已搜完");
  await expect(results).toContainText("独立搜索命中");
  await expect(
    panel.getByRole("button", { name: "刷新", exact: true }),
  ).toHaveCount(0);
  await expect(panel.getByRole("region", { name: "顺序投影列表" })).toHaveCount(
    0,
  );
  expect(state.searches).toHaveLength(1);
  expect(state.searches[0]).toMatchObject({
    lineage: "diag",
    query,
    limit: 32,
  });
  expect(new URL(state.searches[0].url).searchParams.get("q")).toBe(query);
  expect(state.searches[0].url).toContain("%26");
  expect(state.searches[0].url).toContain("%23");
  expect(state.searches[0].url).toContain("%2B");

  await panel.getByRole("button", { name: "清除搜索" }).click();
  await expect(results).toHaveCount(0);
  await expect(panel.getByTestId("live-message")).toHaveCount(2);
  await panel.getByRole("button", { name: "加载更多" }).click();
  await expect(panel.getByTestId("live-message")).toHaveCount(3);
  await expect(panel).toContainText("顺序三");
  expect(state.pages.some((request) => request.after === 2)).toBe(true);
  expect(state.pages.some((request) => request.after === 99)).toBe(false);
  expect(state.deltaRequested).toBe(false);
});

test("搜索显示空结果和错误，空白输入不发送查询并恢复顺序视图", async ({
  page,
}) => {
  const state = await mount(page, {
    sessions: [sessionView("diag", "Search states fixture")],
    projection: (_lineage, after) =>
      after === 0
        ? livePage([item(1, "原顺序内容")], false)
        : livePage([], false, after),
    search: (_lineage, query) =>
      query === "fail" ? null : { query, authority: "history-only", hits: [] },
  });
  const panel = await openProjection(page, /Search states fixture/);
  const input = panel.getByRole("searchbox", { name: "搜索投影正文" });
  await input.fill("absent");
  await panel.getByRole("button", { name: "搜索", exact: true }).click();
  await expect(
    panel.getByRole("region", { name: "投影搜索结果" }),
  ).toContainText("未找到匹配的已上传投影正文");
  await input.fill("fail");
  await panel.getByRole("button", { name: "搜索", exact: true }).click();
  await expect(panel.getByRole("alert")).toContainText("无法搜索历史投影");
  await input.fill("   ");
  await expect(panel.getByRole("region", { name: "投影搜索结果" })).toHaveCount(
    0,
  );
  await expect(
    panel.getByRole("region", { name: "顺序投影列表" }),
  ).toContainText("原顺序内容");
  await panel.getByRole("button", { name: "搜索", exact: true }).click();
  expect(state.searches).toHaveLength(2);
  expect(state.deltaRequested).toBe(false);
});

test("清空查询后丢弃同一会话的迟到搜索命中", async ({ page }) => {
  let release!: () => void;
  const pending = new Promise<void>((resolve) => {
    release = resolve;
  });
  const state = await mount(page, {
    sessions: [sessionView("diag", "Search cancel fixture")],
    projection: (_lineage, after) =>
      after === 0
        ? livePage([item(1, "稳定顺序内容")], false)
        : livePage([], false, after),
    search: async (_lineage, query) => {
      if (query === "delayed") await pending;
      return {
        query,
        authority: "history-only",
        hits: [
          item(
            40,
            query === "delayed" ? "LATE-CLEARED-HIT" : "REPLACEMENT-HIT",
          ),
        ],
      };
    },
  });
  const panel = await openProjection(page, /Search cancel fixture/);
  const input = panel.getByRole("searchbox", { name: "搜索投影正文" });
  await input.fill("delayed");
  await panel.getByRole("button", { name: "搜索", exact: true }).click();
  await expect(
    panel.getByRole("region", { name: "投影搜索结果" }),
  ).toContainText("正在搜索历史投影");
  await input.fill("");
  await expect(
    panel.getByRole("region", { name: "顺序投影列表" }),
  ).toContainText("稳定顺序内容");
  await input.fill("replacement");
  await panel.getByRole("button", { name: "搜索", exact: true }).click();
  const results = panel.getByRole("region", { name: "投影搜索结果" });
  await expect(results).toContainText("REPLACEMENT-HIT");
  const response = page.waitForResponse(
    (res) =>
      res.url().includes("/live/search?") &&
      new URL(res.url()).searchParams.get("q") === "delayed",
  );
  release();
  await response;
  await expect(results).toContainText("REPLACEMENT-HIT");
  await expect(results).not.toContainText("LATE-CLEARED-HIT");
  expect(state.searches).toHaveLength(2);
});

test("切换 lineage 后丢弃旧会话的迟到搜索响应", async ({ page }) => {
  let release!: () => void;
  const pending = new Promise<void>((resolve) => {
    release = resolve;
  });
  const state = await mount(page, {
    sessions: [
      sessionView("alpha", "Search Alpha fixture"),
      sessionView("beta", "Search Beta fixture"),
    ],
    projection: (lineage, after) =>
      after === 0
        ? livePage([item(1, `${lineage}顺序内容`)], false)
        : livePage([], false, after),
    search: async (lineage, query) => {
      if (lineage === "alpha") await pending;
      return {
        query,
        authority: "history-only",
        hits: [item(55, `${lineage}-SEARCH-HIT`)],
      };
    },
  });
  const panel = await openProjection(page, /Search Alpha fixture/);
  await panel
    .getByRole("searchbox", { name: "搜索投影正文" })
    .fill("alpha search");
  await panel.getByRole("button", { name: "搜索", exact: true }).click();
  await expect(
    panel.getByRole("region", { name: "投影搜索结果" }),
  ).toContainText("正在搜索历史投影");
  await page.getByRole("button", { name: /Search Beta fixture/ }).click();
  await expect(
    page.getByRole("button", { name: "对话", exact: true }),
  ).toHaveAttribute("aria-pressed", "true");
  await page.getByRole("button", { name: "历史", exact: true }).click();
  await page.getByTestId("history-subtab-projection").click();
  const beta = page.getByRole("region", { name: "实时投影" });
  await expect(beta).toContainText("beta顺序内容");
  await expect(
    beta.getByRole("searchbox", { name: "搜索投影正文" }),
  ).toHaveValue("");
  const response = page.waitForResponse((res) =>
    res.url().includes("/lineages/alpha/live/search?"),
  );
  release();
  await response;
  await expect(beta.getByRole("region", { name: "投影搜索结果" })).toHaveCount(
    0,
  );
  await expect(beta).not.toContainText("alpha-SEARCH-HIT");
  expect(state.deltaRequested).toBe(false);
});

test("搜索响应最多展示32条，拒绝超过UTF8查询上限的输入", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const state = await mount(page, {
    sessions: [sessionView("diag", "Search bound fixture")],
    projection: (_lineage, after) => livePage([], false, after),
    search: (_lineage, query) => ({
      query,
      authority: "history-only",
      hits: Array.from({ length: 40 }, (_, index) =>
        item(index + 1, `bounded-hit-${index}`),
      ),
    }),
  });
  const panel = await openProjection(page, /Search bound fixture/);
  const input = panel.getByRole("searchbox", { name: "搜索投影正文" });
  await input.fill("bounded".repeat(30));
  await panel.getByRole("button", { name: "搜索", exact: true }).click();
  await expect(panel.getByTestId("live-search-hit")).toHaveCount(32);
  await expect(panel).toContainText("本次返回 32 条有限命中");
  await expect
    .poll(() =>
      page.evaluate(
        () => document.documentElement.scrollWidth <= window.innerWidth,
      ),
    )
    .toBe(true);
  await input.fill("界".repeat(86));
  await panel.getByRole("button", { name: "搜索", exact: true }).click();
  await expect(panel.getByRole("alert")).toContainText(
    "最多 256 个 UTF-8 字节",
  );
  expect(state.searches).toHaveLength(1);
  expect(state.deltaRequested).toBe(false);
});
