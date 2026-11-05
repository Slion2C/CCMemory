import { test, expect } from "@playwright/test";
import { EventEmitter } from "node:events";
import { createServer, type Server } from "node:http";
import type { ChildProcess } from "node:child_process";
import {
  base,
  binary,
  buildServerBinary,
  stopServer,
  waitForLaunchesToFinish,
  type ServerHandle,
} from "./helpers";

test.describe.configure({ timeout: 3000 });

// No browser, Go binary or real process killing. These mocks pin child-event
// ordering, and disposable loopback HTTP servers prove fetch/body deadlines.
class MockChild extends EventEmitter {
  exitCode: number | null = null;
  signalCode: string | null = null;
  pid = 123;
  kills = 0;
  killAction: () => void = () => {};
  kill() {
    this.kills++;
    this.killAction();
    return true;
  }
}

function handle(child: MockChild): ServerHandle {
  return {
    process: child as unknown as ChildProcess,
    url: "http://unused.invalid",
    logs: () => "",
  };
}

test("buildServerBinary forwards a native deadline and rebuilds on every call", () => {
  const messages: string[] = [];
  const original = console.info;
  let calls = 0;
  console.info = (message: string) => {
    messages.push(message);
  };
  try {
    const execute: Parameters<typeof buildServerBinary>[0] = (
      command,
      args,
      options,
    ) => {
      calls++;
      expect(command).toBe("go");
      expect(args).toEqual(["build", "-o", binary, "./cmd/agentrepo"]);
      expect(options).toEqual({
        cwd: base,
        stdio: "inherit",
        timeout: 120000,
        killSignal: "SIGKILL",
      });
    };
    buildServerBinary(execute);
    buildServerBinary(execute);
    expect(calls).toBe(2); // No cross-spec cache or existing-binary shortcut.
    expect(
      messages.filter((message) => message === "[e2e build] start go build"),
    ).toHaveLength(2);
    expect(
      messages.filter((message) =>
        /^\[e2e build\] finished elapsed=\d+ms$/.test(message),
      ),
    ).toHaveLength(2);
  } finally {
    console.info = original;
  }
});

test("buildServerBinary logs failure duration and rethrows the executor error", () => {
  const messages: string[] = [];
  const original = console.info;
  const failure = new Error("synthetic native build timeout");
  console.info = (message: string) => {
    messages.push(message);
  };
  try {
    let caught: unknown;
    try {
      buildServerBinary(() => {
        throw failure;
      });
    } catch (cause) {
      caught = cause;
    }
    expect(caught).toBe(failure);
    expect(messages[0]).toBe("[e2e build] start go build");
    expect(messages[1]).toMatch(/^\[e2e build\] failed elapsed=\d+ms$/);
    expect(messages).toHaveLength(2);
  } finally {
    console.info = original;
  }
});

test("stopServer immediately accepts an already signal-exited child", async () => {
  const child = new MockChild();
  child.signalCode = "SIGTERM";
  await stopServer(handle(child), 30);
  expect(child.kills).toBe(0);
  expect(child.listenerCount("exit")).toBe(0);
});

for (const timing of ["immediate", "microtask"] as const) {
  test(`stopServer observes ${timing} exit without losing the event`, async () => {
    const child = new MockChild();
    child.killAction = () => {
      const exit = () => {
        child.signalCode = "SIGTERM";
        child.emit("exit", null, "SIGTERM");
      };
      if (timing === "immediate") exit();
      else queueMicrotask(exit);
    };
    await stopServer(handle(child), 100);
    expect(child.kills).toBe(1);
    expect(child.listenerCount("exit")).toBe(0);
    expect(child.listenerCount("error")).toBe(0);
  });
}

test("stopServer has a bounded failure when its own child never exits", async () => {
  const child = new MockChild();
  await expect(stopServer(handle(child), 30)).rejects.toThrow(
    "did not exit within 30ms",
  );
  expect(child.kills).toBe(1);
  expect(child.listenerCount("exit")).toBe(0);
  expect(child.listenerCount("error")).toBe(0);
});

async function listen(server: Server): Promise<string> {
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const address = server.address();
  if (!address || typeof address === "string")
    throw new Error("expected loopback TCP address");
  return `http://127.0.0.1:${address.port}`;
}

async function close(server: Server): Promise<void> {
  const closed = new Promise<void>((resolve, reject) =>
    server.close((error) => (error ? reject(error) : resolve())),
  );
  server.closeAllConnections();
  await closed;
}

for (const stalled of ["headers", "body"] as const) {
  test(`waitForLaunchesToFinish bounds stalled HTTP ${stalled}`, async () => {
    test.setTimeout(3000);
    let requests = 0;
    const server = createServer((_request, response) => {
      requests++;
      if (stalled === "body") {
        response.writeHead(200, { "Content-Type": "application/json" });
        response.write('{"launches":'); // Deliberately never complete JSON/body.
      }
    });
    const url = await listen(server);
    try {
      // A single attempt means a total 100ms budget, not an infinite fetch.
      await waitForLaunchesToFinish(url, 1);
      expect(requests).toBeGreaterThan(0);
    } finally {
      await close(server);
    }
  });
}

test("waitForLaunchesToFinish still polls active launches until completion", async () => {
  let requests = 0;
  const server = createServer((_request, response) => {
    requests++;
    response.writeHead(200, { "Content-Type": "application/json" });
    response.end(
      JSON.stringify({
        launches: [{ status: requests === 1 ? "running" : "exited" }],
      }),
    );
  });
  const url = await listen(server);
  try {
    await waitForLaunchesToFinish(url, 10);
    expect(requests).toBe(2);
  } finally {
    await close(server);
  }
});
