import assert from "node:assert/strict";
import test from "node:test";
import {
  buildRunnerPairCommand,
  countDevices,
  countTokens,
  deviceStatusKind,
  filterDevices,
  filterTokens,
  formatAdminTime,
  formatScopeEntry,
  sortDevices,
} from "./adminDrawerModel.ts";
import type { AccessTokenMetadata, DeviceInfo } from "./api.ts";

const makeDevice = (
  id: string,
  overrides: Partial<DeviceInfo> = {},
): DeviceInfo => ({
  id,
  name: id,
  status: "active",
  online: false,
  capabilities: { agents: [] },
  ...overrides,
});

const makeToken = (
  id: string,
  overrides: Partial<AccessTokenMetadata> = {},
): AccessTokenMetadata => ({
  id,
  label: id,
  allowedRepos: ["git:github.com/team/project-a"],
  createdAt: "2026-01-01T00:00:00Z",
  expiresAt: "2099-01-01T00:00:00Z",
  status: "active",
  ...overrides,
});

test("devices sort online first, then offline by recency, then revoked", () => {
  const ordered = sortDevices([
    makeDevice("revoked-1", { status: "revoked", online: true }),
    makeDevice("offline-old", { lastSeenAt: "2026-11-01T00:00:00Z" }),
    makeDevice("offline-never"),
    makeDevice("offline-new", { lastSeenAt: "2026-11-20T00:00:00Z" }),
    makeDevice("online-a", {
      online: true,
      lastSeenAt: "2026-11-25T10:00:00Z",
    }),
    makeDevice("online-b", {
      online: true,
      lastSeenAt: "2026-11-26T10:00:00Z",
    }),
  ]);
  assert.deepEqual(
    ordered.map((d) => d.id),
    [
      "online-b",
      "online-a",
      "offline-new",
      "offline-old",
      "offline-never",
      "revoked-1",
    ],
  );
  assert.equal(deviceStatusKind(ordered[5]), "revoked");
});

test("device counts and filtering match status, hostname, agent and scope", () => {
  const list = [
    makeDevice("dev-1", {
      name: "MIBOOK",
      online: true,
      os: "windows",
      hostname: "mibook-pro",
      capabilities: {
        agents: [{ name: "codex", version: "0.42", available: true }],
      },
      allowedRepos: ["*"],
    }),
    makeDevice("dev-2", {
      name: "Linux Box",
      online: false,
      os: "linux",
      allowedRepos: ["git:github.com/team/alpha"],
    }),
    makeDevice("dev-3", {
      name: "Old Mac",
      status: "revoked",
      online: false,
    }),
  ];
  assert.deepEqual(countDevices(list), {
    all: 3,
    online: 1,
    offline: 1,
    revoked: 1,
  });
  assert.deepEqual(
    filterDevices(list, "online", "").map((d) => d.id),
    ["dev-1"],
  );
  assert.deepEqual(
    filterDevices(list, "all", "codex").map((d) => d.id),
    ["dev-1"],
  );
  assert.deepEqual(
    filterDevices(list, "all", "alpha").map((d) => d.id),
    ["dev-2"],
  );
  assert.deepEqual(
    filterDevices(list, "revoked", "mac").map((d) => d.id),
    ["dev-3"],
  );
});

test("token counts and filtering match status, label and allowed repos", () => {
  const list = [
    makeToken("t1", { label: "研发协作者", status: "active" }),
    makeToken("t2", {
      label: "旧令牌",
      status: "revoked",
      allowedRepos: ["*"],
    }),
    makeToken("t3", {
      label: "过期令牌",
      status: "expired",
      allowedRepos: ["git:github.com/team/beta"],
    }),
  ];
  assert.deepEqual(countTokens(list), {
    all: 3,
    active: 1,
    revoked: 1,
    expired: 1,
  });
  assert.deepEqual(
    filterTokens(list, "active", "").map((t) => t.id),
    ["t1"],
  );
  assert.deepEqual(
    filterTokens(list, "all", "beta").map((t) => t.id),
    ["t3"],
  );
  assert.deepEqual(
    filterTokens(list, "revoked", "旧").map((t) => t.id),
    ["t2"],
  );
});

test("formatAdminTime handles valid, empty and zero timestamps", () => {
  assert.equal(formatAdminTime(undefined), "—");
  assert.equal(formatAdminTime(""), "—");
  assert.equal(formatAdminTime("0001-01-01T00:00:00Z"), "—");
  assert.equal(formatAdminTime("not-a-date"), "—");
  const formatted = formatAdminTime("2026-11-26T03:18:10Z");
  assert.match(formatted, /2026/);
  assert.match(formatted, /\d{2}:\d{2}/);
});

test("formatScopeEntry distinguishes wildcard, git and local keys", () => {
  assert.deepEqual(formatScopeEntry("*"), {
    label: "全部仓库",
    title: "*",
    isAll: true,
  });
  assert.deepEqual(formatScopeEntry("git:github.com/team/project-a"), {
    label: "team/project-a",
    title: "git:github.com/team/project-a",
    isAll: false,
  });
  assert.deepEqual(formatScopeEntry("local:dev-1:abcdef123456"), {
    label: "本机 · abcdef12",
    title: "local:dev-1:abcdef123456",
    isAll: false,
  });
  assert.deepEqual(formatScopeEntry("local:hub:hub-1234"), {
    label: "Hub 临时会话",
    title: "local:hub:hub-1234",
    isAll: false,
  });
});

test("buildRunnerPairCommand uses placeholder token and quotes device name safely", () => {
  assert.equal(
    buildRunnerPairCommand("https://hub.example.com/"),
    "agentrepo runner --hub-url https://hub.example.com --pair-token <配对码>",
  );
  assert.equal(
    buildRunnerPairCommand("http://127.0.0.1:7434", "办公室 笔记本"),
    'agentrepo runner --hub-url http://127.0.0.1:7434 --pair-token <配对码> --device-name "办公室 笔记本"',
  );
  const cmd = buildRunnerPairCommand("http://127.0.0.1:7434", 'my"dev\n$1');
  assert.ok(!cmd.includes("\n"));
  assert.ok(cmd.includes("<配对码>"));
});
