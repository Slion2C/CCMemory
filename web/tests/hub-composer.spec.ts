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

test("未运行的会话不显示输入框", async ({ page }) => {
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
  await expect(page.getByTestId("hub-composer")).toHaveCount(0);
});
