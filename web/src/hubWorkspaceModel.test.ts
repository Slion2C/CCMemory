import assert from "node:assert/strict";
import test from "node:test";
import {
  buildSessionGroups,
  friendlyProjectName,
  groupCandidatesByDirectory,
  isEphemeralHubProject,
  isGeneratedDirName,
  isRunnerManagedPath,
  runnerStartReadiness,
  sessionGroupFolded,
  summarizeProjects,
  type Candidate,
  type SessionGroup,
  type View,
} from "./hubWorkspaceModel.ts";

const view = (
  id: string,
  repoKey: string,
  projectId?: string,
  running = false,
): View => ({
  id,
  title: id,
  agent: "codex",
  repoKey,
  updatedAt: "2026-11-20T10:00:00Z",
  state: {
    lineageId: id,
    projectId,
    currentRun: running ? "run" : "",
    runs: running
      ? {
          run: {
            id: "run",
            state: "running",
            runtime: { deviceId: "a", runtimeId: "rt", generation: 1 },
            copyId: "copy",
          },
        }
      : {},
    historyHead: { historyOffset: 0, recordCount: 0, chainHash: "" },
    recoverable: false,
  },
  copies: [],
});

const project = (id: string, name: string, repoKeys: string[]) => ({
  id,
  name,
  repoKeys,
  defaults: {},
});

const candidate = (id: string, cwd: string, selected = false): Candidate => ({
  id,
  deviceId: "a",
  nativeKey: id,
  repoKey: "local:a:cwd",
  title: id,
  agent: "codex",
  cwd,
  selected,
  present: true,
  syncedRecords: 0,
  updatedAt: "2026-11-20T10:00:00Z",
});

const byLabel = (groups: SessionGroup[], label: string) => {
  const group = groups.find((item) => item.label === label);
  assert.ok(group, `missing group ${label}`);
  return group;
};

test("private Hub identities collapse into one 新建会话 group", () => {
  const projects = {
    real: project("real", "alpha", ["git:github.com/acme/alpha"]),
    e1: project("e1", "local:hub:hub-1", ["local:hub:hub-1"]),
    e2: project("e2", "local:hub:hub-2", ["local:hub:hub-2"]),
  };
  const groups = buildSessionGroups(
    [
      view("alpha-1", "git:github.com/acme/alpha", "real"),
      view("hub-1", "local:hub:hub-1", "e1"),
      view("hub-2", "local:hub:hub-2", "e2"),
    ],
    projects,
    {},
    "",
    "all",
    (id) => id ?? "",
  );
  assert.equal(groups.length, 2);
  const hub = byLabel(groups, "未归属会话");
  assert.equal(hub.items.length, 2);
  assert.equal(hub.isCatalogProject, false);
  assert.equal(byLabel(groups, "alpha").isCatalogProject, true);
});

test("a Hub project linked to a Git repository stops being a placeholder", () => {
  assert.equal(
    isEphemeralHubProject({
      name: "local:hub:hub-1",
      repoKeys: ["local:hub:hub-1", "git:github.com/acme/demo"],
    }),
    false,
  );
  assert.equal(
    isEphemeralHubProject({
      name: "local:hub:hub-1",
      repoKeys: ["local:hub:hub-1"],
    }),
    true,
  );
});

test("a crowded list folds inactive history but keeps active groups open", () => {
  const projects = {
    alpha: project("alpha", "alpha", ["git:github.com/acme/alpha"]),
    beta: project("beta", "beta", ["git:github.com/acme/beta"]),
    e1: project("e1", "local:hub:hub-1", ["local:hub:hub-1"]),
    e2: project("e2", "local:hub:hub-2", ["local:hub:hub-2"]),
  };
  const views = [
    view("alpha-1", "git:github.com/acme/alpha", "alpha", true),
    view("beta-1", "git:github.com/acme/beta", "beta"),
    view("hub-1", "local:hub:hub-1", "e1"),
    view("hub-2", "local:hub:hub-2", "e2"),
  ];
  const groups = buildSessionGroups(
    views,
    projects,
    {},
    "",
    "all",
    (id) => id ?? "",
  );
  // The running group leads the order.
  assert.equal(groups[0].label, "alpha");
  const folded = (group: SessionGroup) =>
    sessionGroupFolded(group, {
      totalSessions: 16,
      query: "",
      filter: "all",
      selected: "",
      overrides: {},
    });
  assert.equal(folded(byLabel(groups, "alpha")), false);
  assert.equal(folded(byLabel(groups, "beta")), true);
  assert.equal(folded(byLabel(groups, "未归属会话")), true);
  // A small list stays fully open and a search always opens matches.
  assert.equal(
    sessionGroupFolded(byLabel(groups, "beta"), {
      totalSessions: 4,
      query: "",
      filter: "all",
      selected: "",
      overrides: {},
    }),
    false,
  );
  assert.equal(
    sessionGroupFolded(byLabel(groups, "beta"), {
      totalSessions: 4,
      query: "beta",
      filter: "all",
      selected: "",
      overrides: {},
    }),
    false,
  );
  // An explicit operator choice wins over the heuristic.
  assert.equal(
    sessionGroupFolded(byLabel(groups, "alpha"), {
      totalSessions: 4,
      query: "",
      filter: "all",
      selected: "",
      overrides: { alpha: true },
    }),
    true,
  );
});

test("the active filter keeps only running sessions", () => {
  const views = [
    view("alpha-1", "git:github.com/acme/alpha", "alpha", true),
    view("beta-1", "git:github.com/acme/beta", "beta"),
  ];
  const groups = buildSessionGroups(
    views,
    {
      alpha: project("alpha", "alpha", ["git:github.com/acme/alpha"]),
      beta: project("beta", "beta", ["git:github.com/acme/beta"]),
    },
    {},
    "",
    "active",
    (id) => id ?? "",
  );
  assert.equal(groups.length, 1);
  assert.equal(groups[0].label, "alpha");
  assert.equal(groups[0].activeCount, 1);
});

test("Runner-managed directories are recognised and grouped apart", () => {
  assert.equal(
    isRunnerManagedPath("D:/agentrepo-runner/runner/workspaces/hub-1"),
    true,
  );
  assert.equal(isRunnerManagedPath("E:/work/demo"), false);
  const groups = groupCandidatesByDirectory([
    candidate("c1", "E:/work/demo"),
    candidate("c2", "e:/work/demo/"),
    candidate("c3", "E:/work/other"),
    candidate("c4", "D:/agentrepo-runner/runner/workspaces/hub-1", true),
  ]);
  assert.equal(groups.length, 3);
  assert.equal(groups.at(-1)?.managed, true);
  const demo = groups.find((group) => group.label === "demo");
  assert.ok(demo);
  assert.equal(demo.items.length, 2);
  assert.deepEqual(
    groups.map((group) => group.label),
    ["demo", "other", "Runner 托管工作目录"],
  );
});

test("hash-per-session cache directories group under their parent", () => {
  const groups = groupCandidatesByDirectory([
    candidate("h1", `D:/cache/local-agent/${"a".repeat(64)}`),
    candidate("h2", `D:\\cache\\local-agent\\${"b".repeat(64)}`),
    candidate("h3", `D:/cache/local-agent/${"c".repeat(64)}`),
  ]);
  assert.equal(groups.length, 1);
  assert.equal(groups[0].kind, "generated");
  assert.equal(groups[0].label, "local-agent");
  assert.equal(groups[0].fullPath, "D:/cache/local-agent/*");
  assert.equal(groups[0].items.length, 3);
});

test("single-session directories merge only when there are several", () => {
  const merged = groupCandidatesByDirectory([
    candidate("s1", "E:/work/alpha"),
    candidate("s2", "E:/work/beta"),
    candidate("m1", "E:/work/project", true),
    candidate("m2", "E:/work/project"),
  ]);
  const singletons = merged.find((group) => group.key === "dir:singletons");
  assert.ok(singletons);
  assert.equal(singletons.label, "其他目录（单会话）");
  assert.equal(singletons.kind, "singletons");
  assert.equal(singletons.items.length, 2);
  assert.equal(
    merged.some((group) => group.label === "alpha" || group.label === "beta"),
    false,
  );

  const lone = groupCandidatesByDirectory([candidate("s1", "E:/work/alpha")]);
  assert.equal(lone.length, 1);
  assert.equal(lone[0].kind, "directory");
  assert.equal(lone[0].label, "alpha");
});

test("generated directory names are recognised without matching real names", () => {
  assert.equal(isGeneratedDirName("a".repeat(64)), true);
  assert.equal(
    isGeneratedDirName("0ccf78f7-8618-4c9e-b314-0e5dd4109874"),
    true,
  );
  assert.equal(
    isGeneratedDirName("hub-90bd6be5-5b07-4580-8416-4e558618869f"),
    true,
  );
  assert.equal(isGeneratedDirName("local-agent"), false);
  assert.equal(isGeneratedDirName("dir-d-ai-tools-new-item"), false);
});

test("a hash-named project shows its parent directory instead", () => {
  const name = "d".repeat(64);
  assert.equal(
    friendlyProjectName({ name, repoKeys: [] }, [
      { path: `D:/NeuInk/data/cache/local-agent/${name}` },
    ]),
    `local-agent · ${"d".repeat(8)}`,
  );
  assert.equal(friendlyProjectName({ name: "demo", repoKeys: [] }), "demo");
});

test("project summaries hide empty and Hub-private placeholders", () => {
  const views = [
    view("real-1", "git:github.com/acme/demo", "real"),
    view("hub-1", "local:hub:hub-1", "hub"),
  ];
  const catalog = {
    projects: {
      real: project("real", "demo", ["git:github.com/acme/demo"]),
      empty: project("empty", "empty-dir", ["local:a:abcdef12"]),
      hub: project("hub", "local:hub:hub-1", ["local:hub:hub-1"]),
    },
    workspaces: {
      ws: {
        id: "ws",
        projectId: "real",
        deviceId: "a",
        path: "E:/work/demo",
        kind: "repository",
        status: "available",
        dirty: false,
        observedAt: "2026-11-20T10:00:00Z",
      },
    },
  };
  const { effective, placeholders } = summarizeProjects(catalog, views, [
    {
      id: "a",
      name: "Runner A",
      status: "active",
      online: true,
      capabilities: { agents: [] },
    },
  ]);
  assert.deepEqual(
    effective.map((item) => item.name),
    ["demo"],
  );
  assert.equal(effective[0].onlineRunners, 1);
  assert.deepEqual(placeholders.map((item) => item.id).sort(), [
    "empty",
    "hub",
  ]);
  assert.equal(placeholders.find((item) => item.id === "hub")?.name, "hub-1");
});

test("runnerStartReadiness classifies direct, checkpoint, online and offline states", () => {
  const devices = [
    {
      id: "a",
      name: "Runner A",
      status: "active",
      online: true,
      capabilities: { agents: [] },
    },
    {
      id: "b",
      name: "Runner B",
      status: "active",
      online: true,
      capabilities: { agents: [] },
    },
    {
      id: "c",
      name: "Runner C",
      status: "active",
      online: false,
      capabilities: { agents: [] },
    },
  ];
  const deviceName = (id?: string) =>
    devices.find((d) => d.id === id)?.name ?? id ?? "";

  // Brand-new session with no copies -> direct everywhere.
  const fresh = view("fresh", "git:github.com/acme/demo", "real");
  assert.equal(
    runnerStartReadiness(fresh, "b", devices, deviceName).kind,
    "direct",
  );

  // Session with copy on Runner A, no checkpoint yet:
  const onA: View = {
    ...view("on-a", "git:github.com/acme/demo", "real"),
    copies: [
      {
        copyId: "copy-a",
        deviceId: "a",
        nativeKey: "nat-a",
        syncedRecords: 3,
      },
    ],
    state: {
      ...view("on-a", "git:github.com/acme/demo", "real").state,
      deviceCopies: { a: "copy-a" },
      restorable: false,
    },
  };
  assert.equal(
    runnerStartReadiness(onA, "a", devices, deviceName).kind,
    "direct",
  );
  const bNeeds = runnerStartReadiness(onA, "b", devices, deviceName);
  assert.equal(bNeeds.kind, "needs_checkpoint_online");
  assert.equal(bNeeds.sourceDeviceId, "a");

  // A local copy can resume in place only in its own directory. A recorded
  // managed workspace that moved the session elsewhere needs a checkpoint —
  // even on the Runner that holds the copy.
  const moved = runnerStartReadiness(onA, "a", devices, {
    workspacePath: "D:\\managed\\hub-on-a",
    nativeCwd: "D:\\project\\demo",
  });
  assert.equal(moved.kind, "needs_checkpoint_online");
  assert.equal(moved.sourceDeviceId, "a");
  // The same directory (Windows case and separator differences included) stays
  // direct.
  const same = runnerStartReadiness(onA, "a", devices, {
    workspacePath: "d:/PROJECT/demo/",
    nativeCwd: "D:\\project\\demo",
  });
  assert.equal(same.kind, "direct");

  // Once restorable checkpoint exists, Runner B can restore from checkpoint.
  const restorableOnA: View = {
    ...onA,
    state: { ...onA.state, restorable: true },
  };
  assert.equal(
    runnerStartReadiness(restorableOnA, "b", devices, deviceName).kind,
    "checkpoint",
  );

  // A restorable directory snapshot is labelled explicitly and needs no Git
  // repository on the target.
  const directoryRestore: View = {
    ...restorableOnA,
    state: {
      ...restorableOnA.state,
      restorableCheckpoint: "checkpoint-dir",
      checkpoints: {
        "checkpoint-dir": {
          coversThrough: { historyOffset: 0, recordCount: 3, chainHash: "" },
          recoverability: "partial",
          captureMode: "quiesced",
          archived: false,
          code: { kind: "directory" },
        },
      },
    },
  };
  const directoryReadiness = runnerStartReadiness(
    directoryRestore,
    "b",
    devices,
    deviceName,
  );
  assert.equal(directoryReadiness.kind, "checkpoint");
  assert.match(directoryReadiness.optionSuffix, /目录快照/);

  // If the only copy is on offline Runner C, Runner B sees needs_checkpoint_offline.
  const onOfflineC: View = {
    ...view("on-c", "git:github.com/acme/demo", "real"),
    copies: [
      {
        copyId: "copy-c",
        deviceId: "c",
        nativeKey: "nat-c",
        syncedRecords: 3,
      },
    ],
    state: {
      ...view("on-c", "git:github.com/acme/demo", "real").state,
      deviceCopies: { c: "copy-c" },
      restorable: false,
    },
  };
  const bBlocked = runnerStartReadiness(onOfflineC, "b", devices, deviceName);
  assert.equal(bBlocked.kind, "needs_checkpoint_offline");
  assert.equal(bBlocked.sourceDeviceId, "c");
});
