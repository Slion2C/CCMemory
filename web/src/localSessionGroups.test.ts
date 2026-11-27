import assert from "node:assert/strict";
import test from "node:test";
import type { RepositorySummary, Session } from "./api.ts";
import {
  HUB_TEMP_GROUP,
  groupLocalSessions,
  groupRepositories,
  groupWorkspaces,
  sessionGroupKey,
  sessionGroupName,
} from "./localSessionGroups.ts";

const session = (key: string, overrides: Partial<Session> = {}): Session => ({
  key,
  id: key,
  agent: "codex",
  title: key,
  cwd: `D:/work/${key}`,
  project: `D:/work/${key}`,
  updated: "2026-11-26T00:00:00Z",
  size: 1,
  favorite: false,
  hidden: false,
  ...overrides,
});

const repository = (
  repoKey: string,
  name: string,
  overrides: Partial<RepositorySummary> = {},
): RepositorySummary => ({
  repoKey,
  name,
  localOnly: false,
  sessionCount: 1,
  workspaces: [],
  ...overrides,
});

test("Runner-managed Hub workspaces merge into one temporary group", () => {
  const sessions = [
    session("a", {
      project:
        "D:\\agentrepo-runner\\runner\\workspaces\\hub-90bd6be5-5b07-4580-8416-4e558618869f",
      repoKey: "local:dev:a07247819ffd1a93",
      repoName: "hub-90bd6be5-5b07-4580-8416-4e558618869f",
      localOnly: true,
    }),
    session("b", {
      project:
        "D:\\agentrepo-runner\\runner\\workspaces\\hub-378d1dd2-1c6f-49d5-aab8-df334a960944",
      repoKey: "local:dev:ca9b4411e28cb43a",
      repoName: "hub-378d1dd2-1c6f-49d5-aab8-df334a960944",
      localOnly: true,
    }),
  ];
  const groups = groupLocalSessions(sessions);
  assert.equal(groups.length, 1);
  assert.equal(groups[0].key, HUB_TEMP_GROUP);
  assert.equal(
    sessionGroupName(groups[0].key, groups[0].items, []),
    "Hub 临时会话",
  );
});

test("a Git identity wins over a generated cache leaf", () => {
  const repoKey = "git:github.com/slion2c/neuink";
  const hash = "b".repeat(64);
  const sessions = [
    session("a", {
      project: `D:/NeuInk/data/cache/local-agent/${hash}`,
      repoKey,
    }),
  ];
  assert.equal(sessionGroupKey(sessions[0]), repoKey);
  assert.equal(
    sessionGroupName(repoKey, sessions, [repository(repoKey, "neuink")]),
    "neuink",
  );
});

test("local generated directories aggregate under their parent", () => {
  const sessions = [
    session("a", {
      project: `D:/cache/agent/${"a".repeat(64)}`,
      repoKey: "local:dev:1111",
    }),
    session("b", {
      project: `D:\\cache\\agent\\${"c".repeat(64)}`,
      repoKey: "local:dev:2222",
    }),
  ];
  const groups = groupLocalSessions(sessions);
  assert.equal(groups.length, 1);
  assert.equal(groups[0].key, "generated:d:/cache/agent");
  assert.equal(sessionGroupName(groups[0].key, groups[0].items, []), "agent");
});

test("plain local identities keep their directory name", () => {
  const sessions = [
    session("a", {
      project: "D:\\extra func",
      repoKey: "local:dev:3babc8b4",
      repoName: "extra func",
    }),
  ];
  assert.equal(sessionGroupKey(sessions[0]), "local:dev:3babc8b4");
  assert.equal(
    sessionGroupName("local:dev:3babc8b4", sessions, []),
    "extra func",
  );
});

test("merged groups expose every covered repository and directory", () => {
  const sessions = [
    session("a", {
      project:
        "D:\\agentrepo-runner\\runner\\workspaces\\hub-90bd6be5-5b07-4580-8416-4e558618869f",
      repoKey: "local:dev:1111",
    }),
    session("b", {
      project:
        "D:\\agentrepo-runner\\runner\\workspaces\\hub-378d1dd2-1c6f-49d5-aab8-df334a960944",
      repoKey: "local:dev:2222",
    }),
  ];
  const repositories = [
    repository("local:dev:1111", "hub-90bd", {
      workspaces: [
        {
          deviceId: "dev",
          deviceName: "MIBOOK",
          online: true,
          cwd: "D:/a",
          project: "D:/a",
          repoKey: "local:dev:1111",
          repoName: "hub-90bd",
          localOnly: true,
          worktreeRoot: "",
          commonDir: "",
          remoteUrl: "",
          headSha: "",
          clean: true,
          statusKnown: true,
          isGit: false,
          updatedAt: "",
        },
      ],
    }),
    repository("local:dev:2222", "hub-378d", {
      workspaces: [
        {
          deviceId: "dev",
          deviceName: "MIBOOK",
          online: true,
          cwd: "D:/b",
          project: "D:/b",
          repoKey: "local:dev:2222",
          repoName: "hub-378d",
          localOnly: true,
          worktreeRoot: "",
          commonDir: "",
          remoteUrl: "",
          headSha: "",
          clean: true,
          statusKnown: true,
          isGit: false,
          updatedAt: "",
        },
      ],
    }),
    repository("git:github.com/x/y", "other"),
  ];
  const group = groupRepositories(HUB_TEMP_GROUP, sessions, repositories);
  assert.deepEqual(
    group.map((repo) => repo.repoKey),
    ["local:dev:1111", "local:dev:2222"],
  );
  assert.deepEqual(
    groupWorkspaces(group).map((workspace) => workspace.cwd),
    ["D:/a", "D:/b"],
  );
  // A normal group only sees its own repository.
  assert.deepEqual(
    groupRepositories("local:dev:1111", [sessions[0]], repositories).map(
      (repo) => repo.repoKey,
    ),
    ["local:dev:1111"],
  );
});
