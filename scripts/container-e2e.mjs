// Host Hub + two Linux Runner containers. No database writes or protocol mocks.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import {
  existsSync,
  mkdirSync,
  readFileSync,
  writeFileSync,
  openSync,
  closeSync,
  copyFileSync,
} from "node:fs";
import { dirname, resolve, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { createServer } from "node:net";
import { setTimeout as delay } from "node:timers/promises";

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const run = process.env.E2E_RUN || "local";
assert.match(run, /^[a-z0-9][a-z0-9-]{0,32}$/);
const dir = join(repo, "work", "container-e2e", run);
const stateFile = join(dir, "stack.json");
const envFile = join(dir, "stack.env");
const composeFile = join(repo, "tests", "container", "compose.yaml");
const project = `agentrepo-e2e-${run}`;
const port = Number(process.env.E2E_PORT || 17433);
const url = `http://127.0.0.1:${port}`;
const password = process.env.AGENTREPO_ADMIN_PASSWORD || "123456";
let cookie = "",
  browser,
  page;
const checks = [];
function command(bin, args, options = {}) {
  return execFileSync(bin, args, {
    cwd: repo,
    windowsHide: true,
    encoding: "utf8",
    maxBuffer: 8 * 1024 * 1024,
    ...options,
  });
}
function compose(...args) {
  return command("docker", [
    "compose",
    "--env-file",
    envFile,
    "-f",
    composeFile,
    ...args,
  ]);
}
function inRunner(which, ...args) {
  return compose("exec", "-T", `runner-${which}`, ...args);
}
function container(which) {
  return compose("ps", "-q", `runner-${which}`).trim();
}
function passed(name) {
  checks.push({ name, passed: true, at: new Date().toISOString() });
  console.log(`PASS ${name}`);
}
async function request(path, body, expected = 200) {
  const response = await fetch(url + path, {
    method: body === undefined ? "GET" : "POST",
    headers: {
      "Content-Type": "application/json",
      Origin: url,
      ...(cookie ? { Cookie: cookie } : {}),
    },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
    signal: AbortSignal.timeout(8000),
  });
  if (path === "/api/auth/login")
    cookie = response.headers.get("set-cookie")?.split(";")[0] || "";
  const data = await response.json();
  assert.equal(response.status, expected, `${path}: ${JSON.stringify(data)}`);
  return data;
}
async function wait(name, fn, timeout = 45000) {
  const end = Date.now() + timeout;
  let last;
  while (Date.now() < end) {
    try {
      const value = await fn();
      if (value) return value;
    } catch (e) {
      last = e;
    }
    await delay(400);
  }
  throw new Error(`Timed out: ${name}${last ? `; ${last.message}` : ""}`);
}
const sessions = () => request("/api/hub/sessions");
const state = (id) => request(`/api/hub/protocol/lineages/${id}`);
const currentRun = (s) => s.runs?.[s.currentRun];
const cmd = (id, action, deviceId = "", requestId = "") =>
  request(`/api/hub/sessions/${id}/commands`, { action, deviceId, requestId });
async function login() {
  await request("/api/auth/login", { password });
  return true;
}
async function lease(id, mode, deviceId) {
  return wait(`${id} ${mode} lease`, async () => {
    const s = await state(id);
    return (
      s.lease?.mode === mode &&
      (!deviceId || s.lease.runtime.deviceId === deviceId) &&
      s
    );
  });
}
async function build() {
  const buildDir = join(dir, "build");
  mkdirSync(buildDir, { recursive: true });
  if (process.platform === "win32")
    command(
      process.env.ComSpec || "cmd.exe",
      ["/d", "/s", "/c", "npm run build"],
      { cwd: join(repo, "web"), stdio: "inherit" },
    );
  else
    command("npm", ["run", "build"], {
      cwd: join(repo, "web"),
      stdio: "inherit",
    });
  console.log("Building host Hub and Linux Runner binaries…");
  command(
    "go",
    ["build", "-trimpath", "-o", join(dir, "hub.exe"), "./cmd/agentrepo"],
    { stdio: "inherit" },
  );
  const linuxEnv = {
    ...process.env,
    GOOS: "linux",
    GOARCH: "amd64",
    CGO_ENABLED: "0",
  };
  command(
    "go",
    [
      "build",
      "-trimpath",
      "-o",
      join(buildDir, "agentrepo"),
      "./cmd/agentrepo",
    ],
    { env: linuxEnv, stdio: "inherit" },
  );
  command(
    "go",
    [
      "build",
      "-trimpath",
      "-o",
      join(buildDir, "fake-agent"),
      "./tests/container/fake-agent",
    ],
    { env: linuxEnv, stdio: "inherit" },
  );
  copyFileSync(
    join(repo, "tests/container/Dockerfile"),
    join(buildDir, "Dockerfile"),
  );
  command(
    "docker",
    ["build", "--pull=false", "-t", "agentrepo-runner-e2e:local", buildDir],
    { stdio: "inherit" },
  );
}
async function up() {
  mkdirSync(dir, { recursive: true });
  const saved = existsSync(stateFile)
    ? JSON.parse(readFileSync(stateFile))
    : null;
  if (saved) {
    assert.equal(saved.port, port, "E2E_PORT must match the existing stack");
    if (!saved.stopped) {
      await login();
      compose("up", "-d");
      await wait(
        "two reconnected Runners",
        async () =>
          (await request("/api/hub/devices")).devices.filter((d) => d.online)
            .length === 2,
      );
      console.log(`Existing stack: ${url}`);
      return;
    }
  }
  assert.equal(
    process.platform,
    "win32",
    "Host lifecycle currently targets Windows; runners run Linux",
  );
  await new Promise((ok, no) => {
    const s = createServer();
    s.once("error", no);
    s.listen(port, "127.0.0.1", () => s.close(ok));
  });
  if (!saved) await build();
  const out = openSync(join(dir, "hub.stdout.log"), "a"),
    err = openSync(join(dir, "hub.stderr.log"), "a");
  const hub = spawn(
    join(dir, "hub.exe"),
    [
      "hub",
      "--port",
      String(port),
      "--data-dir",
      join(dir, "hub"),
      "--public-origin",
      `http://host.docker.internal:${port}`,
    ],
    {
      cwd: repo,
      detached: true,
      windowsHide: true,
      stdio: ["ignore", out, err],
      env: { ...process.env, AGENTREPO_ADMIN_PASSWORD: password },
    },
  );
  closeSync(out);
  closeSync(err);
  hub.unref();
  writeFileSync(
    stateFile,
    JSON.stringify(
      {
        project,
        port,
        pid: hub.pid,
        executable: join(dir, "hub.exe"),
        dataDir: join(dir, "hub"),
        url,
      },
      null,
      2,
    ),
  );
  await wait("host Hub ready", login);
  if (!saved) {
    const a = await request("/api/hub/devices/pairing-tokens", {
      deviceName: "E2E Runner A",
      allowedRepos: ["*"],
      confirmAllRepos: true,
    });
    const b = await request("/api/hub/devices/pairing-tokens", {
      deviceName: "E2E Runner B",
      allowedRepos: ["*"],
      confirmAllRepos: true,
    });
    writeFileSync(
      envFile,
      `E2E_PROJECT=${project}\nE2E_HUB_URL=http://host.docker.internal:${port}\nRUNNER_A_PAIR_TOKEN=${a.token}\nRUNNER_B_PAIR_TOKEN=${b.token}\n`,
    );
  }
  console.log(compose("up", "-d"));
  await wait("two connected Linux Runners", async () => {
    const { devices } = await request("/api/hub/devices");
    return devices.filter((d) => d.online && d.os === "linux").length === 2;
  });
  // Pair codes are one-time secrets. Saved device tokens stay only in volumes.
  writeFileSync(
    envFile,
    `E2E_PROJECT=${project}\nE2E_HUB_URL=http://host.docker.internal:${port}\n`,
  );
  console.log(
    `Hub ready on host: ${url}\nRunners: ${project} (independent volumes)`,
  );
}
async function openBrowser() {
  const { chromium } = await import(
    pathToFileURL(join(repo, "web/node_modules/playwright/index.mjs"))
  );
  browser = await chromium.launch({
    headless: true,
    channel: process.env.PLAYWRIGHT_CHANNEL || "chrome",
  });
  const context = await browser.newContext({
    viewport: { width: 1440, height: 1000 },
  });
  const value = cookie.slice(cookie.indexOf("=") + 1);
  await context.addCookies([{ name: "agentrepo_session", value, url }]);
  page = await context.newPage();
  await page.goto(url);
}
async function terminalInput(id, text) {
  // The browser uses the real cookie-authenticated WS, mode lock and PTY.
  await page.evaluate(
    async ({ id, text }) => {
      await new Promise((ok, no) => {
        const ws = new WebSocket(
          `${location.origin.replace(/^http/, "ws")}/api/hub/executions/${id}/terminal`,
        );
        ws.binaryType = "arraybuffer";
        const timer = setTimeout(() => {
          ws.close();
          no(new Error("terminal writable/echo timeout"));
        }, 12000);
        let sent = false,
          output = "";
        ws.onopen = () =>
          ws.send(JSON.stringify({ type: "mode", writable: true }));
        ws.onerror = () => {
          clearTimeout(timer);
          no(new Error("terminal websocket failed"));
        };
        ws.onmessage = (e) => {
          if (typeof e.data === "string") {
            const msg = JSON.parse(e.data);
            if (msg.type === "mode" && msg.writable && !sent) {
              sent = true;
              ws.send(new TextEncoder().encode(text + "\r"));
            }
          } else {
            output += new TextDecoder().decode(e.data);
            if (output.includes("E2E_ECHO:" + text)) {
              clearTimeout(timer);
              ws.close();
              ok(true);
            }
          }
        };
      });
    },
    { id, text },
  );
}
async function snapshot(name, mode) {
  await page.reload();
  await page.locator(".hub-session-button").first().click();
  await page
    .getByRole("region", { name: "会话租约" })
    .locator(`.lease-${mode}`)
    .waitFor();
  await page.screenshot({ path: join(dir, `${name}.png`), fullPage: true });
}
async function stop(id) {
  await cmd(id, "stop");
  return wait(`${id} stopped with complete checkpoint`, async () => {
    const s = await state(id);
    const r = currentRun(s);
    if (r?.state !== "stopped" || !s.recoverable) return false;
    assert.equal(r.evidence.supervisor, "linux-pid-namespace");
    assert.equal(r.evidence.activeProcesses, 0);
    return s;
  });
}
async function test() {
  await up();
  await login();
  await openBrowser();
  const { devices } = await request("/api/hub/devices");
  const a = devices.find((d) => d.name === "E2E Runner A"),
    b = devices.find((d) => d.name === "E2E Runner B");
  assert.ok(a?.online && b?.online);
  const inventory = await wait("79 discovered candidates", async () => {
    const v = await request(`/api/hub/candidates?deviceId=${a.id}`);
    return v.candidates.length === 79 && v;
  });
  assert.equal(
    (await sessions()).length,
    0,
    "tests require a fresh E2E_RUN (preserved stacks are never reset implicitly)",
  );
  assert.ok(inventory.candidates.every((c) => !c.selected));
  passed("79 discovered local sessions create no cloud sessions or history");
  const selected = inventory.candidates.find(
    (c) => c.title === "E2E imported session 01",
  );
  assert.ok(selected);
  const body = { deviceId: a.id, id: selected.id, selected: true };
  const imported = await request("/api/hub/listening", body),
    id = imported.lineageId;
  await request("/api/hub/listening", body);
  let s = await lease(id, "observed", a.id);
  assert.equal(s.historyHead.recordCount, 1);
  assert.equal((await sessions()).length, 1);
  passed(
    "explicit idempotent import claims observed lease; 78 unselected sessions stay local",
  );
  await snapshot("observed-lease", "observed");
  inRunner("a", "fake-agent", "discover");
  // More than one regular Runner tick: discovery must remain unchanged.
  await delay(6200);
  assert.equal(
    (await request(`/api/hub/candidates?deviceId=${a.id}`)).candidates.length,
    79,
    "periodic protocol work discovered a new native file",
  );
  await page.getByRole("button", { name: "刷新会话", exact: true }).click();
  await wait(
    "Hub-requested native discovery",
    async () =>
      (await request(`/api/hub/candidates?deviceId=${a.id}`)).candidates
        .length === 80,
  );
  assert.equal((await sessions()).length, 1);
  passed(
    "new local file stays undiscovered across periodic ticks until Hub refresh requests one scan",
  );
  // No web refresh request is needed to upload the append.
  inRunner("a", "fake-agent", "append", "E2E listener update");
  await wait(
    "listener pushes update",
    async () => (await state(id)).historyHead.recordCount === 2,
  );
  await lease(id, "observed", a.id);
  passed("listening Runner pushes native append while idle");
  const generation = (await state(id)).lease.runtime.generation;
  compose("restart", "runner-a");
  await wait("listener survives Runner restart", async () => {
    const next = await state(id);
    return (
      next.lease?.mode === "observed" &&
      next.lease.runtime.generation > generation
    );
  });
  inRunner("a", "fake-agent", "append", "E2E after restart");
  await wait(
    "restart append",
    async () => (await state(id)).historyHead.recordCount === 3,
  );
  assert.equal((await sessions()).length, 1);
  passed(
    "Runner restart restores listening and advances runtime generation without duplicates",
  );
  const cid = container("a"),
    network = `${project}_default`;
  command("docker", ["network", "disconnect", network, cid]);
  try {
    inRunner("a", "fake-agent", "append", "E2E offline buffered");
    await delay(1800);
    assert.equal((await state(id)).historyHead.recordCount, 3);
  } finally {
    command("docker", ["network", "connect", network, cid]);
  }
  await wait(
    "offline append replayed",
    async () => (await state(id)).historyHead.recordCount === 4,
  );
  assert.equal((await sessions()).length, 1);
  passed("network reconnect replays pending history idempotently");
  await request("/api/hub/listening", { ...body, selected: false });
  await wait("observed lease released", async () => !(await state(id)).lease);
  inRunner(
    "a",
    "test",
    "-f",
    "/native/claude/projects/-workspace-demo/11111111-1111-4111-8111-000000000001.jsonl",
  );
  assert.equal((await state(id)).historyHead.recordCount, 4);
  passed(
    "stop listening releases observation responsibility and preserves both copies",
  );
  await request("/api/hub/listening", body);
  await lease(id, "observed", a.id);
  const startAt = Date.now();
  await cmd(id, "start", a.id, "e2e-start-a");
  s = await lease(id, "managed", a.id);
  assert.equal(currentRun(s).state, "running");
  console.log(
    `Start A: ${Date.now() - startAt} ms with 79 unrelated unselected sessions`,
  );
  await snapshot("managed-lease", "managed");
  const starts = inRunner("a", "fake-agent", "starts");
  await cmd(id, "start", a.id, "e2e-start-a");
  assert.equal(
    inRunner("a", "fake-agent", "starts"),
    starts,
    "duplicate start created a process",
  );
  passed(
    "Linux managed startup upgrades to execution lease; duplicate request starts no second Agent",
  );
  await terminalInput(id, "E2E managed input A");
  await wait(
    "managed history uploaded",
    async () => (await state(id)).historyHead.recordCount === 5,
  );
  passed(
    "real browser WebSocket input reaches Linux PTY and syncs native history",
  );
  await request("/api/hub/listening", { ...body, selected: false }, 409);
  await cmd(id, "start", b.id, "e2e-illegal-running-switch").then(
    () => assert.fail("running switch accepted"),
    (e) => assert.match(e.message, /409/),
  );
  passed(
    "active managed run rejects stop-listening and implicit Runner replacement",
  );
  s = await stop(id);
  assert.equal(s.historyHead.recordCount, 5);
  await lease(id, "observed", a.id);
  passed(
    "normal stop confirms namespace tree-zero, publishes checkpoint, then resumes observed duty",
  );
  // Source remains online: test explicit responsibility release, not expiry.
  await cmd(id, "start", b.id, "e2e-start-b");
  s = await lease(id, "managed", b.id);
  assert.equal(s.historyHead.recordCount, 5);
  passed(
    "A yields its observed lease; B materializes and resumes the same cloud lineage",
  );
  await terminalInput(id, "E2E resumed input B");
  await wait(
    "B history continuation",
    async () => (await state(id)).historyHead.recordCount === 6,
  );
  await stop(id);
  compose("stop", "runner-a");
  await wait(
    "A offline",
    async () =>
      !(await request("/api/hub/devices")).devices.find((d) => d.id === a.id)
        .online,
  );
  await cmd(id, "start", b.id, "e2e-offline-source");
  await lease(id, "managed", b.id);
  await terminalInput(id, "E2E source offline input");
  await wait(
    "offline source continuation",
    async () => (await state(id)).historyHead.recordCount === 7,
  );
  await stop(id);
  passed(
    "B continues with source A offline using persisted native copy and cloud history",
  );
  const fresh = "e2e-cloud-fresh";
  await request("/api/hub/sessions", {
    id: fresh,
    title: "E2E cloud-created session",
    agent: "claude",
  });
  await cmd(fresh, "start", b.id, "e2e-fresh-init");
  await wait("bounded initialization before native copy", async () => {
    const v = await state(fresh);
    return (
      currentRun(v)?.state === "initializing" &&
      !v.lease &&
      v.historyHead.recordCount === 0
    );
  });
  await terminalInput(fresh, "E2E first input");
  await lease(fresh, "managed", b.id);
  await wait(
    "first record bound and uploaded",
    async () => (await state(fresh)).historyHead.recordCount === 1,
  );
  const views = await sessions();
  assert.equal(views.find((v) => v.id === fresh).copies.length, 1);
  await stop(fresh);
  passed(
    "cloud empty session accepts first input, binds one native Copy, activates execution lease and seals checkpoint",
  );
  compose("start", "runner-a");
  await wait(
    "A available as cold target",
    async () =>
      (await request("/api/hub/devices")).devices.find((d) => d.id === a.id)
        .online,
  );
  compose("stop", "runner-b");
  await wait(
    "fresh source B offline",
    async () =>
      !(await request("/api/hub/devices")).devices.find((d) => d.id === b.id)
        .online,
  );
  await cmd(fresh, "start", a.id, "e2e-fresh-cold-offline-restore");
  await lease(fresh, "managed", a.id);
  await terminalInput(fresh, "E2E cold restored input A");
  await wait(
    "cold restored history",
    async () => (await state(fresh)).historyHead.recordCount === 2,
  );
  await stop(fresh);
  passed(
    "cold target A restores from Hub checkpoint with source B offline and continues the native session",
  );
  // Restore both containers so the preserved stack is useful for observation.
  compose("start", "runner-b");
  await wait(
    "both runners restored",
    async () =>
      (await request("/api/hub/devices")).devices.filter((d) => d.online)
        .length === 2,
  );
  assert.equal((await sessions()).length, 2);
  const snapshotData = await request("/api/hub/protocol/snapshot");
  writeFileSync(
    join(dir, "protocol-final.json"),
    JSON.stringify(snapshotData, null, 2),
  );
  console.log(
    `E2E complete: ${checks.length} checks. Hub and both Runners remain running: ${url}`,
  );
}
async function down() {
  if (!existsSync(stateFile)) return;
  const saved = JSON.parse(readFileSync(stateFile));
  try {
    console.log(compose("down"));
  } finally {
    // Protect against PID reuse; only terminate this exact test Hub.
    const raw = command("powershell", [
      "-NoProfile",
      "-Command",
      `Get-CimInstance Win32_Process -Filter 'ProcessId=${Number(saved.pid)}' | Select-Object ExecutablePath,CommandLine | ConvertTo-Json -Compress`,
    ]).trim();
    if (raw) {
      const p = JSON.parse(raw);
      if (
        p.ExecutablePath?.toLowerCase() === saved.executable.toLowerCase() &&
        p.CommandLine?.includes(saved.dataDir)
      )
        process.kill(saved.pid);
    }
    writeFileSync(
      stateFile,
      JSON.stringify({ ...saved, stopped: true }, null, 2),
    );
  }
  console.log(
    "Stopped test stack; Hub files and Runner volumes preserved. Use another E2E_RUN for fresh data.",
  );
}
const action = process.argv[2] || "test";
try {
  if (action === "test") await test();
  else if (action === "up") await up();
  else if (action === "down") await down();
  else if (action === "logs") console.log(compose("logs", "--tail", "100"));
  else
    throw new Error(
      "Usage: node scripts/container-e2e.mjs [up|test|logs|down]",
    );
} catch (error) {
  console.error(error.stack);
  if (page) {
    try {
      await page.screenshot({ path: join(dir, "failure.png"), fullPage: true });
    } catch {}
  }
  if (existsSync(envFile)) {
    try {
      writeFileSync(
        join(dir, "runners.log"),
        compose("logs", "--no-color", "--tail", "150"),
      );
    } catch {}
  }
  checks.push({ name: "failure", passed: false, error: error.message });
  process.exitCode = 1;
} finally {
  await browser?.close();
  if (checks.length) {
    mkdirSync(dir, { recursive: true });
    writeFileSync(
      join(dir, "report.json"),
      JSON.stringify(
        {
          url,
          project,
          scope:
            "real Hub and Linux Runners with synthetic Claude Agent; no model validation",
          checks,
        },
        null,
        2,
      ),
    );
  }
}
