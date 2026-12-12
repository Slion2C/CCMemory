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

const view = {
  id: "hub-one",
  title: "输入验收会话",
  agent: "codex",
  repoKey: "git:github.com/acme/demo",
  updatedAt: "2026-11-17T09:00:00Z",
  state: {
    lineageId: "hub-one",
    currentRun: "run-one",
    runs: {
      "run-one": {
        id: "run-one",
        state: "running",
        runtime: { deviceId: "dev-a", runtimeId: "rt-a", generation: 1 },
      },
    },
    historyHead: { historyOffset: 0, recordCount: 1, chainHash: "" },
    lease: undefined,
  },
  copies: [],
};

async function mockHub(page: Page) {
  await page.addInitScript(() => {
    type FakeMessage = { data: unknown };
    class FakeSocket {
      static CONNECTING = 0;
      static OPEN = 1;
      static CLOSING = 2;
      static CLOSED = 3;
      static instances: FakeSocket[] = [];
      readyState = 0;
      binaryType = "arraybuffer";
      sent: unknown[] = [];
      onopen: ((event: Event) => void) | null = null;
      onmessage: ((event: FakeMessage) => void) | null = null;
      onclose: ((event: CloseEvent) => void) | null = null;
      onerror: ((event: Event) => void) | null = null;

      constructor(readonly url: string) {
        FakeSocket.instances.push(this);
        const testWindow = window as unknown as {
          __hubSockets: FakeSocket[];
        };
        testWindow.__hubSockets = FakeSocket.instances;
        queueMicrotask(() => {
          this.readyState = FakeSocket.OPEN;
          this.onopen?.(new Event("open"));
        });
      }

      send(data: unknown) {
        this.sent.push(data);
      }

      emit(message: unknown) {
        this.onmessage?.({ data: JSON.stringify(message) });
      }

      emitBytes(text: string) {
        this.onmessage?.({ data: new TextEncoder().encode(text).buffer });
      }

      close() {
        this.readyState = FakeSocket.CLOSED;
        this.onclose?.(new CloseEvent("close"));
      }
    }
    const testWindow = window as unknown as {
      WebSocket: typeof WebSocket;
      __hubSockets: FakeSocket[];
    };
    testWindow.WebSocket = FakeSocket as unknown as typeof WebSocket;
    testWindow.__hubSockets = FakeSocket.instances;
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
      body = [view];
    } else if (path === "/api/hub/devices") {
      body = {
        devices: [
          { id: "dev-a", name: "MIBOOK", status: "active", online: true },
        ],
      };
    } else if (path === "/api/hub/candidates") {
      body = { candidates: [] };
    } else if (path === "/api/hub/projects") {
      body = { projects: {}, workspaces: {} };
    } else if (path.includes("/attachments")) {
      if (path.endsWith("/materialize")) {
        body = { path: "D:\\work\\.agentrepo\\attachments\\abc-photo.png" };
      } else {
        body = {
          sha256: "a".repeat(64),
          name: "photo.png",
          size: 68,
          mime: "image/png",
        };
      }
    } else if (path.includes("/history")) {
      body = {
        lines: [
          JSON.stringify({
            messages: [{ role: "user", text: "请开始" }],
          }),
        ],
      };
    }
    await route.fulfill({ json: body });
  });
}

async function openSession(page: Page) {
  await page.goto(server.url);
  await page.getByRole("button", { name: /输入验收会话/ }).click();
  // New sessions open on 终端; these protocol tests drive the 对话 view.
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(page.getByTestId("hub-composer")).toBeVisible();
  await expect(page.getByTestId("hub-composer-status")).toContainText(
    "终端已连接",
  );
}

async function emitMode(
  page: Page,
  message: {
    writable: boolean;
    writer: boolean;
    reason?: string;
  },
) {
  await page.evaluate((payload) => {
    const socket = (
      window as unknown as {
        __hubSockets: Array<{ emit: (value: unknown) => void }>;
      }
    ).__hubSockets.at(-1);
    socket?.emit({ type: "mode", ...payload });
  }, message);
}

async function sentFrames(page: Page): Promise<string[]> {
  return page.evaluate(() => {
    const socket = (
      window as unknown as {
        __hubSockets: Array<{ sent: unknown[] }>;
      }
    ).__hubSockets.at(-1);
    return (socket?.sent ?? []).map((frame) =>
      typeof frame === "string"
        ? frame
        : new TextDecoder().decode(frame as Uint8Array),
    );
  });
}

async function emitSize(page: Page, cols: number, rows: number) {
  await page.evaluate(
    (payload) => {
      const socket = (
        window as unknown as {
          __hubSockets: Array<{ emit: (value: unknown) => void }>;
        }
      ).__hubSockets.at(-1);
      socket?.emit({ type: "size", ...payload });
    },
    { cols, rows },
  );
}

async function emitOutput(page: Page, text: string) {
  await page.evaluate((value) => {
    const socket = (
      window as unknown as {
        __hubSockets: Array<{ emitBytes: (text: string) => void }>;
      }
    ).__hubSockets.at(-1);
    socket?.emitBytes(value);
  }, text);
}

async function refreshHistory(page: Page) {
  await page.evaluate(() =>
    window.dispatchEvent(
      new CustomEvent("agentrepo-change", { detail: "history" }),
    ),
  );
}

test.beforeAll(async () => {
  buildServerBinary();
  workspace = createWorkspace("hub-composer-ui-");
  server = await startServer({ workspace });
});

test.afterAll(async () => {
  if (server) await stopServer(server);
  if (workspace) removeWorkspace(workspace);
});

test("对话页自动获取输入锁并写入 PTY，切页签不重建连接", async ({ page }) => {
  await mockHub(page);
  await openSession(page);
  await expect(page.getByTestId("hub-input-lock")).toContainText(
    "输入锁未获取",
  );
  await page.getByTestId("hub-composer-input").fill("hello");
  await page.getByTestId("hub-composer-send").click();
  await expect
    .poll(async () => {
      const frames = await sentFrames(page);
      return frames.some(
        (frame) => typeof frame === "string" && frame.includes('"type":"mode"'),
      );
    })
    .toBe(true);
  await emitMode(page, { writable: true, writer: true });
  await expect
    .poll(async () => {
      const frames = await sentFrames(page);
      return frames.includes("hello\r");
    })
    .toBe(true);
  await expect(page.getByTestId("hub-composer-input")).toHaveValue("");
  await expect(page.getByTestId("hub-input-lock")).toContainText(
    "输入锁已获取",
  );
  const socketsBefore = await page.evaluate(
    () =>
      (
        window as unknown as {
          __hubSockets: unknown[];
        }
      ).__hubSockets.length,
  );
  await page.getByRole("button", { name: "终端", exact: true }).click();
  await page.getByRole("button", { name: "对话", exact: true }).click();
  const socketsAfter = await page.evaluate(
    () =>
      (
        window as unknown as {
          __hubSockets: unknown[];
        }
      ).__hubSockets.length,
  );
  expect(socketsAfter).toBe(socketsBefore);
  await expect(page.getByTestId("hub-input-lock")).toContainText(
    "输入锁已获取",
  );
});

test("终端连接后自动获取输入权并显示在状态栏", async ({ page }) => {
  await mockHub(page);
  await page.goto(server.url);
  await page.getByRole("button", { name: /输入验收会话/ }).click();
  // 终端 is the default tab, so connecting requests the writer lease without a
  // manual toolbar switch.
  await expect
    .poll(async () => {
      const frames = await sentFrames(page);
      return frames.some(
        (frame) => typeof frame === "string" && frame.includes('"type":"mode"'),
      );
    })
    .toBe(true);
  await expect(page.getByTestId("hub-input-access")).toContainText("只读");
  await emitMode(page, { writable: true, writer: true });
  await expect(page.getByTestId("hub-input-access")).toContainText(
    "网页可输入",
  );
});

test("只读时点击状态栏提示抢占并发出 preempt 请求", async ({ page }) => {
  await mockHub(page);
  page.on("dialog", (dialog) => void dialog.accept());
  await page.goto(server.url);
  await page.getByRole("button", { name: /输入验收会话/ }).click();
  // Another window already holds the writer lease.
  await emitMode(page, { writable: true, writer: false });
  const access = page.getByTestId("hub-input-access");
  await expect(access).toContainText("另一窗口输入中 · 抢占");

  await access.click();
  // The normal acquire cannot steal the lease; after the operator confirms,
  // the same request is re-sent with preempt=true.
  await expect
    .poll(async () => {
      const frames = await sentFrames(page);
      return frames.some(
        (frame) =>
          typeof frame === "string" &&
          frame.includes('"preempt":true'),
      );
    })
    .toBe(true);
  await emitMode(page, { writable: true, writer: true });
  await expect(access).toContainText("网页可输入");
});

test("initializing → running 不重建终端挂载与 WebSocket", async ({ page }) => {
  await mockHub(page);
  let runState = "initializing";
  // A later registration wins over mockHub's static session list.
  await page.route("**/api/hub/sessions", (route) =>
    route.fulfill({
      json: [
        {
          ...view,
          state: {
            ...view.state,
            runs: {
              "run-one": { ...view.state.runs["run-one"], state: runState },
            },
          },
        },
      ],
    }),
  );
  await page.goto(server.url);
  await page.getByRole("button", { name: /输入验收会话/ }).click();
  // Keep the 对话 view selected so the terminal renders in the background,
  // which is the state this remount test inspects.
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(page.getByTestId("hub-composer")).toBeVisible();
  const runStateLabel = page.locator(".hub-run-state");
  await expect(runStateLabel).toContainText("已就绪 · 等待首条消息");
  const terminal = page.locator(".hub-terminal-background .live-terminal");
  await expect(terminal).toBeAttached();

  // A remount replaces both the component root and the xterm host node, and
  // opens a second WebSocket; keep a marker to prove the same instances survive.
  await page.evaluate(() => {
    document
      .querySelector(".live-terminal")
      ?.setAttribute("data-mount-marker", "kept");
    document
      .querySelector('[data-testid="terminal-host"]')
      ?.setAttribute("data-mount-marker", "kept");
  });
  const socketCount = () =>
    page.evaluate(
      () =>
        (
          window as unknown as {
            __hubSockets: unknown[];
          }
        ).__hubSockets.length,
    );
  const before = await socketCount();

  runState = "running";
  await page.evaluate(() =>
    window.dispatchEvent(
      new CustomEvent("agentrepo-change", { detail: "executions" }),
    ),
  );
  await expect(runStateLabel).toContainText("运行中");
  await expect(
    page.locator('.live-terminal[data-mount-marker="kept"]'),
  ).toHaveCount(1);
  await expect(
    page.locator('[data-testid="terminal-host"][data-mount-marker="kept"]'),
  ).toHaveCount(1);
  expect(await socketCount()).toBe(before);
});

test("对话输入可附加图片并把 Runner 路径写入 PTY", async ({ page }) => {
  await mockHub(page);
  await openSession(page);
  await page.getByTestId("hub-composer-file").setInputFiles({
    name: "photo.png",
    mimeType: "image/png",
    buffer: Buffer.from(
      "89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c489",
      "hex",
    ),
  });
  await expect(page.getByTestId("hub-composer-attachment")).toContainText(
    "已就绪",
  );
  await page.getByTestId("hub-composer-input").fill("请看图片");
  await page.getByTestId("hub-composer-send").click();
  await emitMode(page, { writable: true, writer: true });
  await expect
    .poll(async () => {
      const frames = await sentFrames(page);
      return frames.some(
        (frame) =>
          frame.includes("用户附加了以下图片") &&
          frame.includes("D:\\work\\.agentrepo\\attachments\\abc-photo.png") &&
          frame.includes("请看图片"),
      );
    })
    .toBe(true);
  await expect(page.getByTestId("hub-composer-attachment")).toHaveCount(0);
});

test("输入锁被拒绝时显示原因且不发送输入", async ({ page }) => {
  await mockHub(page);
  await openSession(page);
  await page.getByTestId("hub-composer-input").fill("blocked");
  await page.getByTestId("hub-composer-send").click();
  await expect
    .poll(async () =>
      (await sentFrames(page)).some(
        (frame) => typeof frame === "string" && frame.includes('"type":"mode"'),
      ),
    )
    .toBe(true);
  await emitMode(page, {
    writable: true,
    writer: false,
    reason: "另一窗口正在输入",
  });
  await expect(page.getByTestId("hub-composer-error")).toContainText(
    "另一窗口正在输入",
  );
  const frames = await sentFrames(page);
  expect(frames.includes("blocked\r")).toBe(false);
  await expect(page.getByTestId("hub-composer-input")).toHaveValue("blocked");
});

test("未运行的会话显示首句启动输入框", async ({ page }) => {
  await mockHub(page);
  await page.route("**/api/hub/sessions", (route) =>
    route.fulfill({
      json: [
        {
          ...view,
          state: {
            ...view.state,
            currentRun: "",
            runs: {},
          },
        },
      ],
    }),
  );
  await page.goto(server.url);
  await page.getByRole("button", { name: /输入验收会话/ }).click();
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(page.getByTestId("hub-composer")).toHaveCount(0);
  await expect(page.getByTestId("hub-first-prompt")).toBeVisible();
  await expect(
    page.getByPlaceholder("输入第一句话，发送后启动会话"),
  ).toBeVisible();
});

test("发送后立刻显示待同步气泡，规范历史到达后平滑替换且不重复", async ({
  page,
}) => {
  await mockHub(page);
  let messages: Array<Record<string, unknown>> = [
    { role: "user", text: "请开始" },
  ];
  // The parent's session count is the only history trigger, so the mock updates
  // the canonical record count together with the records themselves.
  await page.route("**/api/hub/sessions", (route) =>
    route.fulfill({
      json: [
        {
          ...view,
          state: {
            ...view.state,
            historyHead: {
              ...view.state.historyHead,
              recordCount: messages.length,
            },
          },
        },
      ],
    }),
  );
  // A later registration wins over mockHub's generic history route, and this one
  // honours the `after` cursor so an incremental tail read gets only new records.
  await page.route("**/api/hub/protocol/lineages/**/history**", (route) => {
    const after = Number(
      new URL(route.request().url()).searchParams.get("after") ?? 0,
    );
    void route.fulfill({
      json: {
        lines: messages
          .slice(after)
          .map((message) => JSON.stringify({ messages: [message] })),
        through: { recordCount: messages.length },
      },
    });
  });
  await openSession(page);
  await page.getByTestId("hub-composer-input").fill("hello");
  await page.getByTestId("hub-composer-send").click();

  const bubble = page.getByTestId("hub-pending-turn");
  await expect(bubble).toHaveCount(1);
  await expect(bubble).toContainText("发送中…");
  await expect(bubble).toContainText("hello");

  await emitMode(page, { writable: true, writer: true });
  await expect(bubble).toContainText("已发送到终端，等待同步…");
  await expect
    .poll(async () => (await sentFrames(page)).includes("hello\r"))
    .toBe(true);

  // The canonical record arrives (with CRLF) and the local echo disappears.
  messages = [
    ...messages,
    { role: "user", text: "hello\r\n" },
    { role: "assistant", text: "收到" },
  ];
  await refreshHistory(page);
  await expect(page.getByTestId("hub-pending-turn")).toHaveCount(0);
  const conversation = page.getByRole("region", { name: "对话" });
  await expect(conversation.getByText("hello")).toHaveCount(1);
  await expect(conversation.getByText("收到")).toHaveCount(1);
});

test("连按与长按只写入一次终端", async ({ page }) => {
  await mockHub(page);
  await openSession(page);
  await page.getByTestId("hub-composer-input").fill("测试");
  await page.getByTestId("hub-composer-send").click();
  // The asynchronous input lock is still pending; a held Enter and a second
  // Enter must not queue another write.
  await page.evaluate(() => {
    const input = document.querySelector(
      '[data-testid="hub-composer-input"]',
    ) as HTMLTextAreaElement | null;
    input?.dispatchEvent(
      new KeyboardEvent("keydown", {
        key: "Enter",
        bubbles: true,
        repeat: true,
      }),
    );
    input?.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Enter", bubbles: true }),
    );
  });
  await expect(page.getByTestId("hub-pending-turn")).toHaveCount(1);
  await emitMode(page, { writable: true, writer: true });
  await expect
    .poll(async () => (await sentFrames(page)).filter((f) => f === "测试\r").length)
    .toBe(1);
  await expect(page.getByTestId("hub-pending-turn")).toHaveCount(1);
});

test("切换终端与对话页签后待同步气泡仍在", async ({ page }) => {
  await mockHub(page);
  await openSession(page);
  await page.getByTestId("hub-composer-input").fill("持久气泡");
  await page.getByTestId("hub-composer-send").click();
  await emitMode(page, { writable: true, writer: true });
  await expect(page.getByTestId("hub-pending-turn")).toContainText(
    "已发送到终端，等待同步…",
  );
  await page.getByRole("button", { name: "终端", exact: true }).click();
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(page.getByTestId("hub-pending-turn")).toHaveCount(1);
  await expect(page.getByTestId("hub-pending-turn")).toContainText("持久气泡");
});

test("待同步气泡不会跨会话串台或误消", async ({ page }) => {
  const other = {
    ...view,
    id: "hub-two",
    title: "第二个会话",
    state: { ...view.state, lineageId: "hub-two" },
  };
  await mockHub(page);
  await page.route("**/api/hub/sessions", (route) =>
    route.fulfill({ json: [view, other] }),
  );
  await openSession(page);
  await page.getByTestId("hub-composer-input").fill("只在第一个会话");
  await page.getByTestId("hub-composer-send").click();
  await emitMode(page, { writable: true, writer: true });
  await expect(page.getByTestId("hub-pending-turn")).toHaveCount(1);

  // The second session must start without the first session's echo.
  await page.getByRole("button", { name: /第二个会话/ }).click();
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(page.getByTestId("hub-composer")).toBeVisible();
  await expect(page.getByTestId("hub-pending-turn")).toHaveCount(0);

  // Returning to the first session restores its still-unsynced echo.
  await page.getByRole("button", { name: /输入验收会话/ }).click();
  await page.getByRole("button", { name: "对话", exact: true }).click();
  await expect(page.getByTestId("hub-pending-turn")).toHaveCount(1);
  await expect(page.getByTestId("hub-pending-turn")).toContainText(
    "只在第一个会话",
  );
});

test("进入终端自动按可见视口调整，视口变化自动跟随", async ({ page }) => {
  await page.setViewportSize({ width: 900, height: 760 });
  await mockHub(page);
  await openSession(page);
  await emitMode(page, { writable: true, writer: true });
  await emitSize(page, 100, 30);
  const sizeFrames = async () =>
    (await sentFrames(page))
      .map((frame) => {
        try {
          return JSON.parse(frame) as { type?: string; cols?: number };
        } catch {
          return {};
        }
      })
      .filter((frame) => frame.type === "size");

  await page.getByRole("button", { name: "终端", exact: true }).click();
  await expect.poll(async () => (await sizeFrames()).length).toBeGreaterThan(0);
  const autoFitted = (await sizeFrames()).at(-1)!;
  expect(autoFitted.cols).toBeDefined();
  expect(autoFitted.cols!).toBeLessThan(100);

  // With the toolbar gone there is no manual resize: a viewport change is
  // followed automatically by the writer.
  await expect(page.getByTestId("resize-terminal")).toHaveCount(0);
  const fittedCount = (await sizeFrames()).length;
  await page.setViewportSize({ width: 700, height: 720 });
  await expect
    .poll(async () => (await sizeFrames()).length)
    .toBeGreaterThan(fittedCount);
});

test("窄视口下终端可滚动且页面不横向溢出", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await mockHub(page);
  await openSession(page);
  await emitSize(page, 100, 30);
  await emitOutput(
    page,
    Array.from({ length: 40 }, (_, index) => `long line ${index}\r\n`).join(""),
  );
  await page.getByRole("button", { name: "终端", exact: true }).click();

  const metrics = await page.getByTestId("terminal-scroll").evaluate((el) => {
    const style = window.getComputedStyle(el);
    return {
      overflowX: style.overflowX,
      overflowY: style.overflowY,
      overscroll: style.overscrollBehavior,
      scrollWidth: el.scrollWidth,
      clientWidth: el.clientWidth,
    };
  });
  expect(metrics.overflowX).toBe("auto");
  expect(metrics.overflowY).toBe("auto");
  expect(metrics.overscroll).toContain("contain");
  expect(metrics.scrollWidth).toBeGreaterThan(metrics.clientWidth);
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBe(true);
});

test("视口缩小后自动把共享 PTY 调整到可见尺寸", async ({ page }) => {
  await page.setViewportSize({ width: 900, height: 760 });
  await mockHub(page);
  await openSession(page);
  await emitMode(page, { writable: true, writer: true });
  await emitSize(page, 100, 30);
  const sizes = async () =>
    (await sentFrames(page))
      .map((frame) => {
        try {
          return JSON.parse(frame) as { type?: string; cols?: number };
        } catch {
          return {};
        }
      })
      .filter((frame) => frame.type === "size");
  await page.getByRole("button", { name: "终端", exact: true }).click();
  await expect.poll(async () => (await sizes()).length).toBeGreaterThan(0);

  // The local xterm still mirrors the worker-reported 100 columns, so this
  // measurement is the same one the automatic fit uses.
  await page.setViewportSize({ width: 560, height: 720 });
  const expected = await page.evaluate(() => {
    const scroll = document.querySelector<HTMLElement>(
      '.terminal-scroll[data-testid="terminal-scroll"]',
    );
    const screen = document.querySelector<HTMLElement>(
      ".terminal-host .xterm-screen",
    );
    if (!scroll || !screen) return null;
    const rect = screen.getBoundingClientRect();
    const cellWidth = rect.width / 100;
    const style = window.getComputedStyle(scroll);
    const padX =
      (parseFloat(style.paddingLeft) || 0) +
      (parseFloat(style.paddingRight) || 0);
    return Math.floor((scroll.clientWidth - padX - 14) / cellWidth);
  });
  expect(expected).not.toBeNull();
  expect(expected!).toBeGreaterThan(0);

  await expect.poll(async () => (await sizes()).at(-1)?.cols).toBe(expected);
  expect((await sizes()).at(-1)!.cols!).toBeLessThan(100);
});

test("大量输出后终端内部可回溯滚动且不拖走外层页面", async ({ page }) => {
  await mockHub(page);
  await openSession(page);
  await emitMode(page, { writable: true, writer: true });
  await emitSize(page, 100, 30);
  await emitOutput(
    page,
    Array.from({ length: 220 }, (_, index) => `scroll line ${index}\r\n`).join(
      "",
    ),
  );
  await page.getByRole("button", { name: "终端", exact: true }).click();
  const slider = page.locator(
    ".terminal-host .xterm-scrollable-element > .scrollbar.vertical > .slider",
  );
  await expect(slider).toBeAttached();
  const before = await slider.evaluate((el) => (el as HTMLElement).style.top);

  const outerBefore = await page.evaluate(() => {
    const content = document.querySelector<HTMLElement>(".hub-content");
    return content?.scrollTop ?? 0;
  });
  const host = page.getByTestId("terminal-host");
  await host.hover();
  await page.mouse.wheel(0, -360);
  await page.waitForTimeout(300);
  const after = await slider.evaluate((el) => (el as HTMLElement).style.top);
  expect(after).not.toBe(before);
  const outerAfter = await page.evaluate(() => {
    const content = document.querySelector<HTMLElement>(".hub-content");
    return content?.scrollTop ?? 0;
  });
  expect(outerAfter).toBe(outerBefore);
});

async function mockAttachmentFetch(
  page: Page,
  behavior: "hang" | "fail",
): Promise<void> {
  await page.addInitScript((mode: "hang" | "fail") => {
    const state = window as unknown as {
      fetch: typeof fetch;
      __attachmentSignals?: Array<AbortSignal | null | undefined>;
      __attachmentAborted?: boolean;
    };
    const original = window.fetch.bind(window);
    state.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
      const url =
        typeof input === "string"
          ? input
          : input instanceof URL
            ? input.href
            : input.url;
      if (!url.includes("/attachments")) return original(input, init);
      state.__attachmentSignals = state.__attachmentSignals ?? [];
      state.__attachmentSignals.push(init?.signal);
      if (mode === "hang") {
        // Never resolve: only an explicit abort may settle this upload.
        return new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener(
            "abort",
            () => {
              state.__attachmentAborted = true;
              reject(new DOMException("Aborted", "AbortError"));
            },
            { once: true },
          );
        });
      }
      return Promise.resolve(
        new Response(JSON.stringify({ error: "附件上传被拒绝" }), {
          status: 500,
          headers: { "Content-Type": "application/json" },
        }),
      );
    }) as typeof fetch;
  }, behavior);
}

test("切换对话→终端→对话后未发送文字与已选图片草稿仍在", async ({
  page,
}) => {
  await mockHub(page);
  await openSession(page);
  await page.getByTestId("hub-composer-input").fill("还没发送的草稿");
  await page.getByTestId("hub-composer-file").setInputFiles({
    name: "draft.png",
    mimeType: "image/png",
    buffer: Buffer.from(
      "89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c489",
      "hex",
    ),
  });
  await expect(page.getByTestId("hub-composer-attachment")).toContainText(
    "已就绪",
  );

  await page.getByRole("button", { name: "终端", exact: true }).click();
  await expect(page.getByTestId("hub-composer")).toHaveCount(0);
  await page.getByRole("button", { name: "对话", exact: true }).click();

  await expect(page.getByTestId("hub-composer")).toBeVisible();
  await expect(page.getByTestId("hub-composer-input")).toHaveValue(
    "还没发送的草稿",
  );
  await expect(page.getByTestId("hub-composer-attachment")).toContainText(
    "已就绪",
  );
  await expect(page.getByTestId("hub-composer-attachment")).toContainText(
    "draft.png",
  );
});

test("删除上传中的图片草稿会中止在途上传", async ({ page }) => {
  await mockHub(page);
  await mockAttachmentFetch(page, "hang");
  await openSession(page);
  await page.getByTestId("hub-composer-file").setInputFiles({
    name: "photo.png",
    mimeType: "image/png",
    buffer: Buffer.from(
      "89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c489",
      "hex",
    ),
  });
  await expect(page.getByTestId("hub-composer-attachment")).toContainText(
    "上传中",
  );
  await page.getByRole("button", { name: /移除 photo.png/ }).click();
  await expect(page.getByTestId("hub-composer-attachment")).toHaveCount(0);
  await expect
    .poll(() =>
      page.evaluate(
        () =>
          Boolean(
            (window as unknown as { __attachmentAborted?: boolean })
              .__attachmentAborted,
          ),
      ),
    )
    .toBe(true);
});

test("上传失败的草稿会被清理并显示原因", async ({ page }) => {
  await mockHub(page);
  await mockAttachmentFetch(page, "fail");
  await openSession(page);
  await page.getByTestId("hub-composer-file").setInputFiles({
    name: "photo.png",
    mimeType: "image/png",
    buffer: Buffer.from(
      "89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c489",
      "hex",
    ),
  });
  await expect(page.getByTestId("hub-composer-error")).toContainText(
    "附件上传被拒绝",
  );
  await expect(page.getByTestId("hub-composer-attachment")).toHaveCount(0);
});

test("断连后输入锁与可写状态同步清零且输入立即不可用", async ({ page }) => {
  await mockHub(page);
  await openSession(page);
  await emitMode(page, { writable: true, writer: true });
  await expect(page.getByTestId("hub-input-lock")).toContainText(
    "输入锁已获取",
  );

  await page.evaluate(() => {
    const socket = (
      window as unknown as {
        __hubSockets: Array<{ close: () => void }>;
      }
    ).__hubSockets.at(-1);
    socket?.close();
  });
  await expect(page.getByTestId("hub-composer-status")).toContainText(
    "终端连接已断开",
  );
  await expect(page.getByTestId("hub-input-lock")).toContainText(
    "输入锁未获取",
  );
  // The Hub terminal has no toolbar: controls live in the status row.
  await expect(page.getByTestId("resize-terminal")).toHaveCount(0);

  // The stale writable/writer refs must not let a new input through.
  await page.getByTestId("hub-composer-input").fill("closed-input");
  await expect(page.getByTestId("hub-composer-send")).toBeDisabled();
  const frames = await sentFrames(page);
  expect(frames.includes("closed-input\r")).toBe(false);
});

test("释放锁未回帧时再次发送会排队新的获取请求而不是误挂旧回帧", async ({
  page,
}) => {
  await mockHub(page);
  await openSession(page);
  await page.getByTestId("hub-composer-input").fill("first");
  await page.getByTestId("hub-composer-send").click();
  await emitMode(page, { writable: true, writer: true });
  await expect
    .poll(async () => (await sentFrames(page)).includes("first\r"))
    .toBe(true);
  await expect(page.getByTestId("hub-input-lock")).toContainText(
    "输入锁已获取",
  );

  // Release is on the wire; a broadcast that still says writable but not writer
  // arrives from another window before the release answer.
  await page.getByTestId("hub-composer-release").click();
  await emitMode(page, {
    writable: true,
    writer: false,
    reason: "另一个窗口正在输入",
  });

  await page.getByTestId("hub-composer-input").fill("queued");
  await page.getByTestId("hub-composer-send").click();
  const modeRequests = async () =>
    (await sentFrames(page)).filter(
      (frame) => typeof frame === "string" && frame.includes('"type":"mode"'),
    ).length;
  await expect.poll(modeRequests).toBeGreaterThanOrEqual(3);

  // The late release answer must be ignored: it is not the acquire's answer.
  await emitMode(page, { writable: false, writer: false });
  await page.waitForTimeout(150);
  await expect(page.getByTestId("hub-composer-error")).toHaveCount(0);

  // The queued acquire answer finally settles the waiter and writes the text.
  await emitMode(page, { writable: true, writer: true });
  await expect
    .poll(async () => (await sentFrames(page)).includes("queued\r"))
    .toBe(true);
  await expect(page.getByTestId("hub-composer-error")).toHaveCount(0);
});

test("滚轮到达 xterm scrollback 底部边界时透传给外层终端滚动区", async ({
  page,
}) => {
  await mockHub(page);
  await openSession(page);
  await emitMode(page, { writable: true, writer: true });
  // A tall shared PTY makes `.terminal-scroll` itself vertically scrollable.
  await emitSize(page, 100, 80);
  await emitOutput(
    page,
    Array.from({ length: 220 }, (_, index) => `overflow line ${index}\r\n`).join(
      "",
    ),
  );
  await page.getByRole("button", { name: "终端", exact: true }).click();
  const scroll = page.getByTestId("terminal-scroll");
  await expect
    .poll(() =>
      scroll.evaluate((el) => el.scrollHeight > el.clientHeight),
    )
    .toBe(true);

  await page.getByTestId("terminal-host").hover();
  await page.mouse.wheel(0, 600);
  await expect
    .poll(() => scroll.evaluate((el) => el.scrollTop))
    .toBeGreaterThan(0);
});
