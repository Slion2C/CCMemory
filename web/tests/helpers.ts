import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { createHash } from "node:crypto";
import {
  createWriteStream,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import os from "node:os";
import path from "node:path";
import type { Page } from "@playwright/test";

// Shared Playwright bootstrap for the M1.0 specs.
//
// Every spec used to repeat the same five steps: build the binary, make a
// temporary workspace, spawn the service, parse the loopback URL from its log,
// and tear everything down. They also hand-rolled the same JSONL transcript
// writers. These helpers own that plumbing so the specs only describe behavior;
// test names and assertions stay in the specs.
//
// Both native homes and the data directory are isolated per spec: no real
// Codex/Claude installation, login or model call is involved.

export const base = path.resolve("..");
export const binary = path.join(
  base,
  "work",
  process.platform === "win32" ? "agentrepo-e2e.exe" : "agentrepo-e2e",
);

export const delay = (ms: number) =>
  new Promise<void>((resolve) => setTimeout(resolve, ms));

export type Workspace = {
  root: string;
  codexHome: string;
  claudeHome: string;
  /** Isolated OpenCode native home; keeps the real user store out of specs. */
  opencodeHome: string;
  /** Isolated Antigravity native home; otherwise local mode scans the real one. */
  agyHome: string;
  /** Isolated Pi native home. */
  piHome: string;
  /** Isolated Grok native home; otherwise local mode scans the real one. */
  grokHome: string;
  data: string;
};

export type ServerBuildExecutor = (
  command: string,
  args: string[],
  options: {
    cwd: string;
    stdio: "inherit";
    timeout: number;
    killSignal: "SIGKILL";
  },
) => unknown;

/** Build afresh per spec; bound the native call as JS hook timers cannot preempt it. */
export function buildServerBinary(
  execute: ServerBuildExecutor = execFileSync,
): void {
  const started = performance.now();
  let succeeded = false;
  console.info("[e2e build] start go build");
  try {
    mkdirSync(path.join(base, "work"), { recursive: true });
    execute("go", ["build", "-o", binary, "./cmd/agentrepo"], {
      cwd: base,
      stdio: "inherit",
      timeout: 120000,
      killSignal: "SIGKILL",
    });
    succeeded = true;
  } finally {
    const elapsed = Math.round(performance.now() - started);
    console.info(
      `[e2e build] ${succeeded ? "finished" : "failed"} elapsed=${elapsed}ms`,
    );
  }
}

/**
 * Create one isolated workspace. `directories` are translated into real
 * directories before any spec writes into them (working directories, nested
 * transcript folders, and so on).
 */
export function createWorkspace(
  prefix: string,
  directories: string[] = [],
): Workspace {
  const root = mkdtempSync(path.join(os.tmpdir(), prefix));
  const workspace: Workspace = {
    root,
    codexHome: path.join(root, "codex"),
    claudeHome: path.join(root, "claude"),
    opencodeHome: path.join(root, "opencode"),
    agyHome: path.join(root, "agy"),
    piHome: path.join(root, "pi"),
    grokHome: path.join(root, "grok"),
    data: path.join(root, "data"),
  };
  for (const dir of [
    workspace.codexHome,
    workspace.claudeHome,
    workspace.opencodeHome,
    workspace.agyHome,
    workspace.piHome,
    workspace.grokHome,
    workspace.data,
    ...directories,
  ]) {
    mkdirSync(dir, { recursive: true });
  }
  return workspace;
}

export type ServerHandle = {
  process: ChildProcess;
  url: string;
  /** All stdout/stderr text seen so far (startup diagnostics). */
  logs: () => string;
};

export type ServerOptions = {
  workspace: Workspace;
  /** Extra CLI flags, e.g. --codex-bin. */
  args?: string[];
  /** Extra environment variables (merged over process.env). */
  env?: NodeJS.ProcessEnv;
};

/**
 * Start the real service on an ephemeral loopback port and wait for its
 * `http://127.0.0.1:<port>` log line. `--port 0` is required so parallel
 * worktrees never share a port and the Host allow-list matches the real one.
 */
export async function startServer(
  options: ServerOptions,
): Promise<ServerHandle> {
  const { workspace, args = [], env } = options;
  const child = spawn(
    binary,
    [
      "--port",
      "0",
      "--data-dir",
      workspace.data,
      // Hidden workers are the service default (no native console window), so
      // the specs exercise the same launch shape users get. --native-terminal
      // is the opt-in for the visible console and is covered by Go tests.
      "--codex-home",
      workspace.codexHome,
      "--claude-home",
      workspace.claudeHome,
      // Every catalogue Agent gets a default home; keep the real OpenCode,
      // Antigravity and Pi stores (and their CLI cost) out of specs by naming
      // empty ones. Antigravity ignores HOME, so only this flag isolates it.
      "--agent-home",
      `opencode=${workspace.opencodeHome}`,
      "--agent-home",
      `agy=${workspace.agyHome}`,
      "--agent-home",
      `pi=${workspace.piHome}`,
      "--agent-home",
      `grok=${workspace.grokHome}`,
      ...args,
    ],
    {
      windowsHide: true,
      stdio: ["ignore", "pipe", "pipe"],
      env: env ? { ...process.env, ...env } : undefined,
    },
  );
  let logs = "";
  child.stderr!.on("data", (chunk) => (logs += chunk.toString()));
  child.stdout!.on("data", (chunk) => (logs += chunk.toString()));
  for (let i = 0; i < 300; i++) {
    const match = logs.match(/http:\/\/127\.0\.0\.1:\d+/);
    if (match) return { process: child, url: match[0], logs: () => logs };
    if (child.exitCode !== null) {
      throw new Error("AgentRepo exited before listening:\n" + logs);
    }
    await delay(100);
  }
  throw new Error("AgentRepo did not start:\n" + logs);
}

/** Stop only our service child (workers have their own ownership/lifecycle). */
export async function stopServer(
  server: ServerHandle | undefined,
  timeoutMs = 5000,
): Promise<void> {
  if (!server) return;
  const child = server.process;
  // A signal-terminated child has exitCode=null even AFTER emitting "exit".
  const exited = () => child.exitCode !== null || child.signalCode !== null;
  if (exited()) return;
  await new Promise<void>((resolve, reject) => {
    let finished = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const finish = (error?: Error) => {
      if (finished) return;
      finished = true;
      if (timer !== undefined) clearTimeout(timer);
      child.removeListener("exit", onExit);
      child.removeListener("error", onError);
      if (error) reject(error);
      else resolve();
    };
    const onExit = () => finish();
    const onError = (error: Error) => finish(error);
    // Register before kill: even an immediate exit must not be lost.
    child.once("exit", onExit);
    child.once("error", onError);
    timer = setTimeout(
      () =>
        finish(
          new Error(
            `service child ${child.pid ?? "unknown"} did not exit within ${timeoutMs}ms`,
          ),
        ),
      Math.max(0, timeoutMs),
    );
    if (exited()) {
      finish();
      return;
    }
    try {
      child.kill();
    } catch (cause) {
      finish(cause instanceof Error ? cause : new Error(String(cause)));
    }
  });
}

/** Remove a temporary workspace, retrying while a worker still releases files. */
export function removeWorkspace(
  workspace: Workspace | undefined,
  attempts = 10,
): void {
  if (!workspace) return;
  for (let attempt = 0; attempt < attempts; attempt++) {
    try {
      rmSync(workspace.root, { recursive: true, force: true });
      return;
    } catch {
      if (attempt === attempts - 1) return;
      Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 100);
    }
  }
}

/** Write a set of records as newline-delimited JSON. */
export function writeJSONL(
  file: string,
  records: Array<Record<string, unknown>>,
): void {
  mkdirSync(path.dirname(file), { recursive: true });
  writeFileSync(
    file,
    records.map((record) => JSON.stringify(record)).join("\n") + "\n",
  );
}

/** Codex (and generic) transcript writer used by the specs. */
export function writeCodexTranscript(
  file: string,
  records: Array<Record<string, unknown>>,
): void {
  writeJSONL(file, records);
}

export function hashFile(file: string): string {
  return createHash("sha256").update(readFileSync(file)).digest("hex");
}

export type WorkerHandle = {
  process: ChildProcess;
  readLog: () => string;
};

/**
 * Start one worker with piped stdio so a spec can type on the "native" side.
 * Production hidden workers get the null device; AGENTREPO_WORKER_STDIO=1 is
 * the worker's own headless seam and also mirrors its log to this pipe.
 */
export function spawnWorker(
  launchSpec: string,
  nativeLog: string,
): WorkerHandle {
  const output = createWriteStream(nativeLog);
  const child = spawn(binary, ["__terminal", launchSpec], {
    windowsHide: true,
    env: { ...process.env, AGENTREPO_WORKER_STDIO: "1" },
    stdio: ["pipe", "pipe", "pipe"],
  });
  child.stdout!.pipe(output);
  child.stderr!.pipe(output);
  return {
    process: child,
    readLog: () => {
      try {
        return readFileSync(nativeLog, "utf8");
      } catch {
        return "";
      }
    },
  };
}

/**
 * Executable descriptors a real launch records at build time (mirrors
 * internal/agents/{claude,codex}/cli.go). The worker refuses a launch spec
 * without one, so hand-written fixtures carry the same field.
 */
const launchCLI: Record<string, Record<string, unknown>> = {
  codex: { name: "codex", homeVars: [{ name: "CODEX_HOME" }] },
  claude: {
    name: "claude",
    homeVars: [{ name: "CLAUDE_CONFIG_DIR" }],
    hooks: "settings-json",
  },
};

/** Write one launch spec JSON record. */
export function writeLaunchSpec(
  file: string,
  spec: Record<string, unknown>,
): void {
  const agent = typeof spec.agent === "string" ? spec.agent : "";
  const record =
    spec.cli === undefined && launchCLI[agent]
      ? { ...spec, cli: launchCLI[agent] }
      : spec;
  mkdirSync(path.dirname(file), { recursive: true });
  writeFileSync(file, JSON.stringify(record));
}

/**
 * Wait until the worker reported `running`, published its loopback endpoint and
 * the fake Agent printed `marker`. Returns once the browser can attach.
 */
export async function waitForWorkerReady(
  launchSpec: string,
  readLog: () => string,
  marker = "FAKE-READY",
): Promise<void> {
  const endpoint = launchSpec.replace(/\.json$/, ".endpoint");
  const state = launchSpec.replace(/\.json$/, ".state");
  for (let i = 0; i < 300; i++) {
    if (existsSync(endpoint) && existsSync(state)) {
      try {
        const parsed = JSON.parse(readFileSync(state, "utf8")) as {
          status?: string;
        };
        if (parsed.status === "running" && readLog().includes(marker)) return;
      } catch {
        // The worker may still be replacing the state file; retry.
      }
    }
    await delay(100);
  }
  throw new Error("worker terminal did not become ready:\n" + readLog());
}

/** Stop one headless worker, asking it to quit first. */
export async function stopWorker(
  worker: WorkerHandle | undefined,
): Promise<void> {
  if (!worker || worker.process.exitCode !== null) return;
  try {
    worker.process.stdin?.write("quit\r");
  } catch {
    // The stdin pipe may already be gone after an interrupt test.
  }
  await delay(300);
  if (worker.process.exitCode === null) {
    if (process.platform === "win32" && worker.process.pid) {
      execFileSyncTaskkill(worker.process.pid);
    }
    worker.process.kill();
  }
}

function execFileSyncTaskkill(pid: number): void {
  try {
    execFileSync("taskkill", ["/pid", String(pid), "/T", "/F"], {
      windowsHide: true,
    });
  } catch {
    // The process may already have exited.
  }
}

/**
 * Wait until no launch is opening/running, at most attempts*100ms in total.
 * The default remains a 30s grace period for synthetic agents to finish. Each
 * request AND its body share an abort signal; one hung fetch cannot defeat it.
 */
export async function waitForLaunchesToFinish(
  url: string,
  attempts = 300,
): Promise<void> {
  const deadline = performance.now() + Math.max(0, attempts) * 100;
  while (performance.now() < deadline) {
    const remaining = deadline - performance.now();
    const controller = new AbortController();
    const timer = setTimeout(
      () => controller.abort(),
      Math.min(1000, remaining),
    );
    try {
      const response = await fetch(url + "/api/status", {
        signal: controller.signal,
      });
      const body = (await response.json()) as {
        launches?: Array<{ status?: string }>;
      };
      const active = (body.launches ?? []).some(
        (launch) => launch.status === "opening" || launch.status === "running",
      );
      if (!active) return;
    } catch {
      // Preserve the original unavailable-server behavior, but allow bounded
      // request timeouts to retry within the same total grace period.
      if (!controller.signal.aborted) return;
    } finally {
      clearTimeout(timer);
    }
    const pause = Math.min(100, deadline - performance.now());
    if (pause > 0) await delay(pause);
  }
}

/** Open a catalog session's history through the card kebab menu. */
export async function openSessionHistory(page: Page): Promise<void> {
  const card = page.locator(".session-card.selected").first();
  const trigger = card.getByTestId("session-options");
  if ((await trigger.getAttribute("aria-expanded")) !== "true") {
    await trigger.click();
  }
  await card.getByTestId("session-history").click();
}
