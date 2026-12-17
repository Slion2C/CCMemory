import type { Agent, DeviceInfo, RepoWorkspace } from "./api";
import type { Catalog, Project, Workspace } from "./ProjectWorkspaces";
import type {
  Checkpoint,
  CheckpointStatus,
  HistoryPosition,
  RecoveryMap,
} from "./recoveryCheckpoint";

/**
 * Value types and pure lookup/grouping helpers of the Hub workspace.
 *
 * The workspace container, the sidebar, the candidates page, the session detail
 * and the checkpoint section all read the same Hub session shape; keeping the
 * types and the O(N) grouping helpers here keeps the container focused on state
 * orchestration and lets every pane derive its view without re-scanning.
 */

export type Runtime = {
  deviceId: string;
  runtimeId: string;
  generation: number;
};
export type Failure = {
  reason: string;
  processState: string;
  message?: string;
};
export type Run = {
  abortIntegration?: string;
  abortMessage?: string;
  workspaceId?: string;
  integration?: {
    status: string;
    message: string;
    conflicts?: string[];
    at: string;
  };
  restoreCheckpointId?: string;
  worktree?: {
    path: string;
    status: string;
    checkpointId: string;
    bound?: boolean;
  };
  id: string;
  state: string;
  workspacePath?: string;
  runtime: Runtime;
  copyId: string;
  failure?: Failure;
  evidence?: unknown;
  recoveryConfirmed?: boolean;
};
export type Lease = {
  leaseId: string;
  copyId: string;
  mode: string;
  epoch: number;
  runtime: Runtime;
  expiresAt: string;
};

export type State = {
  projectId?: string;
  /** Session-level transport policy. `connect-only` means live control only and
   * no Hub upload of history/checkpoints; an absent value is the historical
   * `sync` behaviour. */
  transportPolicy?: string;
  transportPolicyVersion?: number;
  workspaceBindings?: Record<string, string>;
  deviceCopies?: Record<string, string>;
  deviceWorkspaces?: Record<string, string>;
  checkpointSync?: {
    stage: string;
    detail?: string;
    deviceId: string;
    createdAt: string;
  };
  lineageId: string;
  currentRun?: string;
  runs: Record<string, Run>;
  lease?: Lease;
  historyHead: HistoryPosition;
  restorable?: boolean;
  restorableCheckpoint?: string;
  recoverable: boolean;
  recoverableCheckpoint?: string;
  recovery?: RecoveryMap;
  historyGap?: boolean;
  parent?: { lineageId: string; kind?: string };
  checkpoints?: Record<string, Checkpoint>;
  checkpointRequest?: {
    stage?: string;
    detail?: string;
    id: string;
    deviceId?: string;
    createdAt: string;
  };
  syncRequest?: {
    stage?: string;
    detail?: string;
    id: string;
    deviceId?: string;
    candidateId?: string;
    createdAt: string;
  };
};

export type View = {
  branches?: {
    id: string;
    deviceId: string;
    createdAt: string;
    head: HistoryPosition;
    base: HistoryPosition;
    checkpoint?: Checkpoint;
    progress?: State["checkpointRequest"];
  }[];
  id: string;
  title: string;
  agent: Agent;
  repoKey: string;
  workspace?: RepoWorkspace;
  updatedAt: string;
  state: State;
  copies: { copyId: string; deviceId: string; nativeKey: string }[];
};
export type Candidate = {
  id: string;
  copyId?: string;
  deviceId: string;
  lineageId?: string;
  nativeKey: string;
  repoKey: string;
  title: string;
  agent: Agent;
  cwd: string;
  selected: boolean;
  present: boolean;
  syncedRecords: number;
  updatedAt: string;
};
export function candidateKey(c: Candidate): string {
  return `${c.deviceId}:${c.id}`;
}
// Not listening yet does not mean never imported: a stopped candidate still
// owns a Hub lineage and can be resumed without creating a duplicate session.
export function candidateStatus(
  c: Candidate,
  autoListen = false,
): "listening" | "stopped" | "new" {
  if (!autoListen) return c.lineageId ? "listening" : "new";
  if (c.selected) return "listening";
  return c.lineageId ? "stopped" : "new";
}
export const candidateStatusNames = {
  listening: "监听中",
  stopped: "已停止监听",
  new: "未导入",
} as const;
export function candidateStatusLabel(
  status: "listening" | "stopped" | "new",
  autoListen = false,
): string {
  if (!autoListen && status !== "new") return "已导入";
  return candidateStatusNames[status];
}
export function candidateDir(cwd: string): string {
  return cwd.split(/[\\/]/).filter(Boolean).at(-1) || cwd;
}
export function pathBase(path: string): string {
  return path.split(/[\\/]/).filter(Boolean).at(-1) || path;
}
/** A Runner keeps managed copies of Hub sessions below its own data directory.
 * Those directories are implementation detail, not the operator's projects, so
 * the candidate page groups them apart from real working directories. */
const RUNNER_MANAGED_PATH =
  /(?:^|[\\/])runner[\\/](?:workspaces|worktrees|project-worktrees|repositories)(?:[\\/]|$)/i;
export function isRunnerManagedPath(path: string): boolean {
  return RUNNER_MANAGED_PATH.test(path ?? "");
}
/** Harness caches store one directory per session, named after a content hash
 * or a generated run id. Those leaves are not projects: grouping them by their
 * parent keeps one real workspace from exploding into dozens of one-card
 * sections with meaningless hex titles. */
const GENERATED_DIR_NAME =
  /^(?:[0-9a-f]{16,}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|(?:hub|run)-[0-9a-f-]{8,})$/i;
export function isGeneratedDirName(segment: string): boolean {
  return GENERATED_DIR_NAME.test((segment ?? "").trim());
}
/** Parent of a filesystem path, preserving its original separators. */
export function pathParent(path: string): string {
  const trimmed = (path ?? "").replace(/[\\/]+$/, "");
  const cut = Math.max(trimmed.lastIndexOf("\\"), trimmed.lastIndexOf("/"));
  return cut > 0 ? trimmed.slice(0, cut) : "";
}
const ACTIVE_RUN_STATES = [
  "pending",
  "starting",
  "initializing",
  "running",
  "stopping",
  "stop_unknown",
];
/** A session counts as active while its current run is in flight or a lease is
 * still valid. History-only sessions are inactive and can be folded away. */
export function isSessionActive(v: View): boolean {
  const run = v.state.runs[v.state.currentRun ?? ""];
  if (run && ACTIVE_RUN_STATES.includes(run.state)) return true;
  return leaseMode(v.state.lease) !== "none";
}
/** A Hub-created session owns a private `local:hub:<id>` repository identity.
 * Once a checkpoint links it to a real Git repository the project is no longer
 * a placeholder. Kept tolerant of minimal project payloads. */
export function isEphemeralHubProject(
  project?: { name?: string; repoKeys?: string[] } | null,
  fallbackRepoKey?: string,
): boolean {
  const keys = (project?.repoKeys ?? []).filter(Boolean);
  if (keys.length) return keys.every((key) => key.startsWith("local:hub:"));
  if (project?.name?.startsWith("local:hub:")) return true;
  return !!fallbackRepoKey?.startsWith("local:hub:");
}
/** Operator-facing project title: never the raw `local:hub:<id>` identity. */
export function friendlyProjectName(
  project: { name?: string; repoKeys?: string[] },
  workspaces: { path: string }[] = [],
  fallbackRepoKey = "",
): string {
  const gitKey = (project.repoKeys ?? []).find((key) => key.startsWith("git:"));
  if (gitKey) return repoLabel(gitKey);
  const name = (project.name ?? "").trim();
  if (name && !name.startsWith("local:") && !name.startsWith("git:")) {
    // A cache project is named after a content hash; the parent directory is
    // the only part an operator can recognise.
    if (isGeneratedDirName(name)) {
      const parent = pathParent(workspaces[0]?.path ?? "");
      return parent
        ? `${pathBase(parent)} · ${name.slice(0, 8)}`
        : `${name.slice(0, 8)}…`;
    }
    return name;
  }
  const path = workspaces[0]?.path || fallbackRepoKey;
  if (path.startsWith("git:")) return repoLabel(path);
  if (path && !path.startsWith("local:")) return pathBase(path);
  if (name) return repoLabel(name);
  return "本地项目";
}
export function leaseMode(lease?: Lease): "observed" | "managed" | "none" {
  if (!lease || Date.parse(lease.expiresAt) <= Date.now()) return "none";
  return lease.mode === "managed"
    ? "managed"
    : lease.mode === "observed"
      ? "observed"
      : "none";
}
export const states: Record<string, string> = {
  initializing: "已就绪 · 等待首条消息",
  pending: "等待 Runner 准备",
  starting: "正在启动",
  running: "运行中",
  stopping: "正在停止",
  stopped: "已确认停止",
  stop_unknown: "停止状态未知",
  failed: "启动失败",
  not_started: "尚未启动",
};
export function repoGroupKey(key: string) {
  return key.startsWith("local:hub:") ? "hub:new" : key || "";
}
export function isForkParent(parent?: { kind?: string }): boolean {
  return !!parent && parent.kind !== "handoff";
}
export function sessionTitle(v: View) {
  return isForkParent(v.state.parent)
    ? `分支 · ${v.title.replace(/（分支）$/, "")}`
    : v.title;
}
export function parentKindLabel(parent: { kind?: string }): string {
  return parent.kind === "handoff" ? "交接" : "分支";
}
export function orderSessionFamily(items: View[]) {
  // Index children once so the family walk stays O(N) instead of scanning every
  // session for each parent (the sidebar re-orders each repository group).
  const children = new Map<string, View[]>();
  for (const item of items) {
    const parentId = item.state.parent?.lineageId;
    if (!isForkParent(item.state.parent) || !parentId) continue;
    const list = children.get(parentId);
    if (list) list.push(item);
    else children.set(parentId, [item]);
  }
  const ids = new Set(items.map((v) => v.id));
  const ordered: View[] = [];
  const visited = new Set<string>();
  const visit = (v: View) => {
    if (visited.has(v.id)) return;
    visited.add(v.id);
    ordered.push(v);
    for (const child of children.get(v.id) ?? []) visit(child);
  };
  for (const v of items)
    if (
      !ids.has(v.state.parent?.lineageId ?? "") ||
      !isForkParent(v.state.parent)
    )
      visit(v);
  for (const v of items) visit(v);
  return ordered;
}
export function repositoryGroups(views: View[]) {
  // A legacy local identity can acquire remote evidence in a checkpoint.
  // Share that evidence across its sessions/forks without changing protocol IDs.
  const remoteKeys = new Map<string, string>();
  for (const v of views) {
    const checkpointKey = Object.values(v.state.checkpoints ?? {})
      .filter((cp) => cp.workspace?.repoKey?.startsWith("git:"))
      .sort((a, b) => (b.savedAt ?? "").localeCompare(a.savedAt ?? ""))[0]
      ?.workspace?.repoKey;
    const remote = v.repoKey.startsWith("git:")
      ? v.repoKey
      : v.workspace?.repoKey?.startsWith("git:")
        ? v.workspace.repoKey
        : checkpointKey;
    if (v.repoKey && remote && !remoteKeys.has(v.repoKey))
      remoteKeys.set(v.repoKey, remote);
  }
  const groups = new Map<string, { label: string; items: View[] }>();
  for (const v of views) {
    const key = repoGroupKey(remoteKeys.get(v.repoKey) ?? v.repoKey);
    const group = groups.get(key);
    if (group) group.items.push(v);
    else groups.set(key, { label: repoLabel(key), items: [v] });
  }
  for (const [key, group] of groups) {
    if (!key.startsWith("local:")) continue;
    // Prefer the source session's directory name over a restored fork's path.
    const source =
      group.items.find(
        (v) => !isForkParent(v.state.parent) && v.workspace?.cwd,
      ) ?? group.items.find((v) => v.workspace?.cwd);
    group.label =
      source?.workspace?.repoName ||
      source?.workspace?.cwd.split(/[\\/]/).filter(Boolean).at(-1) ||
      "本地项目";
  }
  const labelCounts = new Map<string, number>();
  for (const group of groups.values())
    labelCounts.set(group.label, (labelCounts.get(group.label) ?? 0) + 1);
  for (const [key, group] of groups) {
    if ((labelCounts.get(group.label) ?? 0) <= 1) continue;
    group.label = key.startsWith("git:")
      ? key.slice(4)
      : `${group.label} · ${key.split(":").at(-1)?.slice(0, 8)}`;
  }
  return groups;
}
export function repoLabel(key: string) {
  if (key.startsWith("git:")) {
    const path = key.slice(4).replace(/\.git$/i, "");
    return path.split(/[\\/]/).filter(Boolean).at(-1) || path;
  }
  if (key === "hub:new") return "Hub 新建会话";
  if (key.startsWith("local:")) {
    const tail = key.split(":").filter(Boolean).at(-1) || "";
    return tail ? `仅限本机 · ${tail.slice(0, 8)}` : "仅限本机";
  }
  return key || "未归属仓库";
}

/** One sidebar session group: a catalog project, a Git repository or the
 * collapsed `Hub 新建会话` bucket. */
export type SessionGroup = {
  key: string;
  label: string;
  items: View[];
  activeCount: number;
  isGit: boolean;
  isCatalogProject: boolean;
};

export type SessionFilter = "all" | "active";

function groupLatest(group: SessionGroup): string {
  let latest = "";
  for (const v of group.items)
    if ((v.updatedAt ?? "") > latest) latest = v.updatedAt ?? "";
  return latest;
}

/** Keep a parent directly before its forks while moving families that are
 * running to the top of their group. */
function orderFamiliesActiveFirst(items: View[]): View[] {
  const ordered = orderSessionFamily(items);
  const present = new Set(ordered.map((v) => v.id));
  const families: View[][] = [];
  for (const v of ordered) {
    const root =
      !isForkParent(v.state.parent) ||
      !present.has(v.state.parent?.lineageId ?? "");
    if (root || !families.length) families.push([v]);
    else families[families.length - 1].push(v);
  }
  return families
    .map((family) => ({
      family,
      active: family.some(isSessionActive) ? 1 : 0,
    }))
    .sort((a, b) => b.active - a.active)
    .flatMap((entry) => entry.family);
}

/** Group the session list for the sidebar.
 *
 * Catalog projects own their group, but a bare `local:hub:<id>` project is the
 * private identity of one Hub-created session: showing one group per session
 * buried the real repositories under a dozen one-line groups. Those collapse
 * into the single `Hub 新建会话` bucket the fallback grouping already used.
 * Without a catalog the repository grouping (remote identity, same-directory
 * aliases) stays authoritative. */
export function buildSessionGroups(
  views: View[],
  projects: Record<string, Project>,
  workspaces: Record<string, Workspace>,
  query: string,
  filter: SessionFilter,
  deviceName: (id?: string) => string,
): SessionGroup[] {
  const groups = new Map<string, SessionGroup>();
  const unassigned: SessionGroup = {
    key: "unassigned",
    label: "未归属会话",
    items: [],
    activeCount: 0,
    isGit: false,
    isCatalogProject: false,
  };
  // Every catalog project is a first-class group, including projects that have
  // no sessions yet. Legacy `local:hub:` placeholder rows are not projects and
  // stay out; their sessions fall into the unassigned bucket until the first
  // explicit start.
  const projectWorkspaces = (id: string) =>
    Object.values(workspaces).filter((w) => w.projectId === id);
  for (const project of Object.values(projects)) {
    if (isEphemeralHubProject(project)) continue;
    const owned = projectWorkspaces(project.id);
    groups.set(project.id, {
      key: project.id,
      label: friendlyProjectName(project, owned, ""),
      items: [],
      activeCount: 0,
      isGit: (project.repoKeys ?? []).some((key) => key.startsWith("git:")),
      isCatalogProject: true,
    });
  }
  // Sessions written before project ids were mandatory, and fixtures without
  // one, still join the project that owns their repository identity.
  const projectForView = (v: View): Project | undefined => {
    const direct = projects[v.state.projectId ?? ""];
    if (direct) return direct;
    const keys = new Set<string>([v.repoKey]);
    if (v.workspace?.repoKey) keys.add(v.workspace.repoKey);
    for (const cp of Object.values(v.state.checkpoints ?? {})) {
      if (cp.workspace?.repoKey) keys.add(cp.workspace.repoKey);
    }
    return Object.values(projects).find((p) =>
      (p.repoKeys ?? []).some((key) => keys.has(key)),
    );
  };
  const repositoryFallback: View[] = [];
  for (const v of views) {
    const project = projectForView(v);
    if (project && !isEphemeralHubProject(project, v.repoKey)) {
      const group = groups.get(project.id);
      if (group) group.items.push(v);
      else
        groups.set(project.id, {
          key: project.id,
          label: friendlyProjectName(
            project,
            v.workspace?.cwd
              ? [{ path: v.workspace.cwd }]
              : projectWorkspaces(project.id),
            v.repoKey,
          ),
          items: [v],
          activeCount: 0,
          isGit: (project.repoKeys ?? []).some((key) =>
            key.startsWith("git:"),
          ),
          isCatalogProject: true,
        });
    } else if (v.repoKey && !v.repoKey.startsWith("local:hub:")) {
      repositoryFallback.push(v);
    } else {
      unassigned.items.push(v);
    }
  }
  // A legacy/partial catalog may not contain a project for every session.
  // Keep the repository grouping authoritative for those rows so they are not
  // flattened into one anonymous bucket.
  for (const [key, fallback] of repositoryGroups(repositoryFallback)) {
    const existing = groups.get(key);
    if (existing) existing.items.push(...fallback.items);
    else
      groups.set(key, {
        key,
        label: fallback.label,
        items: fallback.items,
        activeCount: 0,
        isGit: key.startsWith("git:"),
        isCatalogProject: false,
      });
  }
  if (unassigned.items.length) groups.set(unassigned.key, unassigned);

  const labelCounts = new Map<string, number>();
  for (const group of groups.values())
    labelCounts.set(group.label, (labelCounts.get(group.label) ?? 0) + 1);
  for (const group of groups.values()) {
    if (labelCounts.get(group.label) === 1) continue;
    const project = projects[group.key];
    const gitKey = (project?.repoKeys ?? []).find((key) =>
      key.startsWith("git:"),
    );
    if (gitKey) group.label = gitKey.slice(4).replace(/\.git$/i, "");
  }
  const needle = query.trim().toLowerCase();
  const result: SessionGroup[] = [];
  for (const group of groups.values()) {
    const items = group.items.filter((v) => {
      if (filter === "active" && !isSessionActive(v)) return false;
      return `${group.label} ${group.key} ${v.title} ${v.id} ${v.repoKey} ${v.workspace?.cwd ?? ""} ${deviceName(v.workspace?.deviceId)}`
        .toLowerCase()
        .includes(needle);
    });
    const labelMatches =
      !needle ||
      `${group.label} ${group.key}`.toLowerCase().includes(needle);
    // Empty projects remain visible for browsing, but are hidden by the active
    // filter and by a search that only matched none of their metadata.
    if (filter === "active" && !items.length) continue;
    if (!items.length && !labelMatches) continue;
    group.items = orderFamiliesActiveFirst(items);
    group.activeCount = group.items.filter(isSessionActive).length;
    result.push(group);
  }
  return result.sort((a, b) => {
    const active = Number(b.activeCount > 0) - Number(a.activeCount > 0);
    if (active) return active;
    const unassignedOrder =
      Number(a.key === "unassigned") - Number(b.key === "unassigned");
    if (unassignedOrder) return unassignedOrder;
    const project = Number(b.isCatalogProject) - Number(a.isCatalogProject);
    if (project) return project;
    const git = Number(b.isGit) - Number(a.isGit);
    if (git) return git;
    const updated = groupLatest(b).localeCompare(groupLatest(a));
    if (updated) return updated;
    return a.label.localeCompare(b.label, "zh-Hans-CN");
  });
}
export type SessionFoldOptions = {
  totalSessions: number;
  query: string;
  filter: SessionFilter;
  selected: string;
  overrides: Record<string, boolean>;
};

/** A crowded list folds inactive history groups by default, while a search, the
 * running filter, an active group and the selected session always stay open.
 * An explicit operator toggle always wins. */
export function sessionGroupFolded(
  group: SessionGroup,
  opts: SessionFoldOptions,
): boolean {
  if (opts.query.trim() || opts.filter === "active") return false;
  const override = opts.overrides[group.key];
  if (override !== undefined) return override;
  if (opts.totalSessions <= 8) return false;
  if (group.activeCount > 0) return false;
  if (opts.selected && group.items.some((v) => v.id === opts.selected))
    return false;
  return true;
}
// lineage.State serializes `TransportPolicyConnectOnly` as "connect-only"; a
// few pre-normalization records used the CLI spelling. Treat both as connect-only.
export function connectOnlyState(state?: {
  transportPolicy?: string;
}): boolean {
  const policy = state?.transportPolicy ?? "";
  return policy === "connect-only" || policy === "connect_only";
}

/** Lifecycle of the browser's remote-only preference switch. */
export type ClientPolicyState = "loading" | "ready" | "saving" | "error";

/** One checkpoint with its derived display status, as rendered by the list. */
export type CheckpointRow = Checkpoint & {
  id: string;
  status: CheckpointStatus;
};

/** One launch-workspace choice presented by HubStartPanel. */
export type WorkspaceChoice = {
  value: string;
  label: string;
  detail: string;
  group: "continue" | "other";
  recommended?: boolean;
  path?: string;
};

/** Group consecutive sessions with a stable order (parent before its forks). */
export function indexViewsById(views: View[]): Map<string, View> {
  return new Map(views.map((view) => [view.id, view]));
}

/** Count direct fork children per source session in one pass. */
export function forkCountsByParent(views: View[]): Map<string, number> {
  const counts = new Map<string, number>();
  for (const view of views) {
    const parentId = view.state.parent?.lineageId;
    if (!isForkParent(view.state.parent) || !parentId) continue;
    counts.set(parentId, (counts.get(parentId) ?? 0) + 1);
  }
  return counts;
}

export type CandidateGroupKind =
  "directory" | "generated" | "managed" | "singletons";

/** One collapsible directory section of the Runner-local candidate page. */
export type CandidateGroup = {
  key: string;
  label: string;
  fullPath?: string;
  managed: boolean;
  kind: CandidateGroupKind;
  items: Candidate[];
  listeningCount: number;
};

const CANDIDATE_STATUS_RANK = { listening: 0, stopped: 1, new: 2 } as const;

function candidateDirectoryKey(cwd: string): string {
  return (cwd || "")
    .replace(/\\/g, "/")
    .replace(/\/+$/, "")
    .replace(/^([A-Za-z]):/, (_, drive: string) => `${drive.toLowerCase()}:`)
    .toLowerCase();
}

function compareCandidates(a: Candidate, b: Candidate): number {
  const rank = CANDIDATE_STATUS_RANK[candidateStatus(a)];
  const other = CANDIDATE_STATUS_RANK[candidateStatus(b)];
  if (rank !== other) return rank - other;
  const updated = (b.updatedAt ?? "").localeCompare(a.updatedAt ?? "");
  if (updated) return updated;
  return (a.title || a.nativeKey).localeCompare(
    b.title || b.nativeKey,
    "zh-Hans-CN",
  );
}

function finishGroup(group: CandidateGroup): void {
  group.items.sort(compareCandidates);
  group.listeningCount = group.items.filter(
    (candidate) => candidateStatus(candidate) === "listening",
  ).length;
}

/** Group Runner-local candidates by working directory. Runner-managed copies
 * collect into one trailing section so real projects stay scannable, and
 * hash-per-session cache directories fold into their parent directory. */
export function groupCandidatesByDirectory(
  candidates: Candidate[],
): CandidateGroup[] {
  const groups = new Map<string, CandidateGroup>();
  const push = (
    key: string,
    label: string,
    fullPath: string | undefined,
    kind: CandidateGroupKind,
    candidate: Candidate,
  ) => {
    const existing = groups.get(key);
    if (existing) {
      existing.items.push(candidate);
      return;
    }
    groups.set(key, {
      key,
      label,
      fullPath,
      managed: kind === "managed",
      kind,
      items: [candidate],
      listeningCount: 0,
    });
  };
  for (const candidate of candidates) {
    if (isRunnerManagedPath(candidate.cwd)) {
      push(
        "runner:managed",
        "Runner 托管工作目录",
        undefined,
        "managed",
        candidate,
      );
      continue;
    }
    const parent = pathParent(candidate.cwd);
    if (parent && isGeneratedDirName(candidateDir(candidate.cwd))) {
      const separator = candidate.cwd.includes("\\") ? "\\" : "/";
      push(
        `dir:${candidateDirectoryKey(parent)}`,
        candidateDir(parent) || parent,
        `${parent}${separator}*`,
        "generated",
        candidate,
      );
      continue;
    }
    push(
      `dir:${candidateDirectoryKey(candidate.cwd)}`,
      candidateDir(candidate.cwd) || candidate.cwd || "未知目录",
      candidate.cwd,
      "directory",
      candidate,
    );
  }
  for (const group of groups.values()) finishGroup(group);
  // A row of one-card sections leaves the right half of a wide page empty.
  // Merge single-session real directories into one grid, but keep a lone
  // directory under its own name so a small workspace stays literal.
  const singles = [...groups.values()].filter(
    (group) => group.kind === "directory" && group.items.length === 1,
  );
  if (singles.length >= 2) {
    for (const single of singles) groups.delete(single.key);
    const merged: CandidateGroup = {
      key: "dir:singletons",
      label: "其他目录（单会话）",
      managed: false,
      kind: "singletons",
      items: singles.flatMap((single) => single.items),
      listeningCount: 0,
    };
    finishGroup(merged);
    groups.set(merged.key, merged);
  }
  return [...groups.values()].sort((a, b) => {
    const managed = Number(a.managed) - Number(b.managed);
    if (managed) return managed;
    const listening =
      Number(b.listeningCount > 0) - Number(a.listeningCount > 0);
    if (listening) return listening;
    const size = b.items.length - a.items.length;
    if (size) return size;
    return a.label.localeCompare(b.label, "zh-Hans-CN");
  });
}

/** Runner-managed sections start folded whenever a real directory section
 * exists; a search always opens them so matches are never hidden. */
export function candidateGroupFolded(
  group: CandidateGroup,
  overrides: Record<string, boolean>,
  searching: boolean,
  hasRealGroups: boolean,
): boolean {
  if (searching) return false;
  const override = overrides[group.key];
  if (override !== undefined) return override;
  return group.managed && hasRealGroups;
}

/** Display aggregate of one catalog project for the project overview. */
export type ProjectSummary = {
  id: string;
  name: string;
  subtitle: string;
  workspaceCount: number;
  availableWorkspaceCount: number;
  sessionCount: number;
  activeSessionCount: number;
  onlineRunners: number;
  totalRunners: number;
  isEphemeral: boolean;
  isPlaceholder: boolean;
};

/** Summarize projects for the overview board. Placeholder rows (empty or
 * Hub-created private projects) stay out of the default list so the board shows
 * real projects first. */
export function summarizeProjects(
  catalog: Catalog,
  views: View[],
  devices: DeviceInfo[],
): { effective: ProjectSummary[]; placeholders: ProjectSummary[] } {
  const sessionsByProject = new Map<string, View[]>();
  for (const v of views) {
    const id = v.state.projectId;
    if (!id) continue;
    const list = sessionsByProject.get(id);
    if (list) list.push(v);
    else sessionsByProject.set(id, [v]);
  }
  const workspacesByProject = new Map<string, Workspace[]>();
  for (const w of Object.values(catalog.workspaces ?? {})) {
    const list = workspacesByProject.get(w.projectId);
    if (list) list.push(w);
    else workspacesByProject.set(w.projectId, [w]);
  }
  const online = new Set(devices.filter((d) => d.online).map((d) => d.id));
  const summaries: ProjectSummary[] = [];
  for (const project of Object.values(catalog.projects ?? {})) {
    const workspaces = [...(workspacesByProject.get(project.id) ?? [])].sort(
      (a, b) => a.path.localeCompare(b.path),
    );
    const sessions = sessionsByProject.get(project.id) ?? [];
    const isEphemeral = isEphemeralHubProject(project, sessions[0]?.repoKey);
    const runnerIds = new Set(workspaces.map((w) => w.deviceId));
    const gitKey = (project.repoKeys ?? []).find((key) =>
      key.startsWith("git:"),
    );
    summaries.push({
      id: project.id,
      name: isEphemeral
        ? sessions[0]
          ? sessionTitle(sessions[0])
          : "临时会话"
        : friendlyProjectName(project, workspaces, sessions[0]?.repoKey),
      subtitle: gitKey
        ? gitKey.slice(4).replace(/\.git$/i, "")
        : (workspaces[0]?.path ?? ""),
      workspaceCount: workspaces.length,
      availableWorkspaceCount: workspaces.filter(
        (w) => w.status === "available",
      ).length,
      sessionCount: sessions.length,
      activeSessionCount: sessions.filter(isSessionActive).length,
      onlineRunners: [...runnerIds].filter((id) => online.has(id)).length,
      totalRunners: runnerIds.size,
      isEphemeral,
      isPlaceholder: isEphemeral || (!workspaces.length && !sessions.length),
    });
  }
  const rank = (a: ProjectSummary, b: ProjectSummary) =>
    b.activeSessionCount - a.activeSessionCount ||
    b.workspaceCount - a.workspaceCount ||
    b.sessionCount - a.sessionCount ||
    a.name.localeCompare(b.name, "zh-Hans-CN");
  return {
    effective: summaries.filter((s) => !s.isPlaceholder).sort(rank),
    placeholders: summaries.filter((s) => s.isPlaceholder).sort(rank),
  };
}

export type RunnerStartReadiness = {
  kind:
    | "direct"
    | "checkpoint"
    | "needs_checkpoint_online"
    | "needs_checkpoint_offline";
  sourceDeviceId?: string;
  sourceDeviceName?: string;
  optionSuffix: string;
  hint: string;
};

/** Classifies whether starting `v` on `deviceId` can reuse a local native copy,
 * restore from an existing checkpoint, or needs a fresh checkpoint captured
 * from an online/offline source Runner first. */
/** Exact-path comparison in the spirit of the Runner's SameSessionWorkspace.
 * Git worktree-root equivalence is not modelled here: a false mismatch only
 * costs one extra checkpoint, while a false match makes start fail with
 * checkpoint_lag after the Runner has already been asked to launch. */
function sameWorkspacePath(a: string, b: string): boolean {
  const clean = (p: string) =>
    p.trim().replace(/\\/g, "/").replace(/\/+$/, "");
  const left = clean(a);
  const right = clean(b);
  if (!left || !right) return false;
  const windows = /^[a-zA-Z]:/.test(left) && /^[a-zA-Z]:/.test(right);
  return windows ? left.toLowerCase() === right.toLowerCase() : left === right;
}

export function runnerStartReadiness(
  v: View,
  deviceId: string,
  devices: ReadonlyArray<{ id: string; name?: string; online?: boolean }>,
  options: {
    relocatingWorkspace?: boolean;
    /** Workspace path the operator selected for this start. */
    workspacePath?: string;
    /** Native copy's working directory on the target device. */
    nativeCwd?: string;
  } = {},
): RunnerStartReadiness {
  if (!deviceId) {
    return { kind: "direct", optionSuffix: "", hint: "" };
  }
  const hasHistory =
    v.state.historyHead.recordCount > 0 || v.copies.length > 0;
  if (!hasHistory) {
    return { kind: "direct", optionSuffix: "", hint: "" };
  }
  const copyDevices = new Set<string>();
  for (const c of v.copies) {
    if (c.deviceId) copyDevices.add(c.deviceId);
  }
  for (const id of Object.keys(v.state.deviceCopies ?? {})) {
    if (id) copyDevices.add(id);
  }
  const hasLocalCopy = copyDevices.has(deviceId);
  // A local copy can only be resumed in place when the chosen workspace is the
  // native session's own directory. The Runner refuses a different directory
  // and requires a checkpoint, so the UI must ask for one before starting.
  const workspaceMoved =
    !!options.workspacePath &&
    !!options.nativeCwd &&
    !sameWorkspacePath(options.workspacePath, options.nativeCwd);
  if (hasLocalCopy && !options.relocatingWorkspace && !workspaceMoved) {
    return {
      kind: "direct",
      optionSuffix: " · 本地已有副本",
      hint: "",
    };
  }
  if (v.state.restorable) {
    const checkpoint = v.state.restorableCheckpoint
      ? v.state.checkpoints?.[v.state.restorableCheckpoint]
      : undefined;
    const directorySnapshot = checkpoint?.code?.kind === "directory";
    return {
      kind: "checkpoint",
      optionSuffix: directorySnapshot
        ? " · 可从目录快照恢复"
        : " · 可从检查点恢复",
      hint: directorySnapshot
        ? "检查点携带目录快照；目标空目录会恢复文件，不需要 Git 仓库。"
        : "",
    };
  }
  if (copyDevices.size === 0) {
    return { kind: "direct", optionSuffix: "", hint: "" };
  }
  const deviceLabel = (id: string) =>
    devices.find((d) => d.id === id)?.name || id;
  let onlineSource = "";
  let firstSource = "";
  for (const id of copyDevices) {
    if (!firstSource) firstSource = id;
    const d = devices.find((item) => item.id === id);
    if (d?.online) {
      onlineSource = id;
      break;
    }
  }
  if (onlineSource) {
    const name = deviceLabel(onlineSource);
    return {
      kind: "needs_checkpoint_online",
      sourceDeviceId: onlineSource,
      sourceDeviceName: name,
      optionSuffix: ` · 将先从 ${name} 保存检查点`,
      hint: `当前缺少覆盖最新历史的检查点，点击后将先从 ${name} 自动保存检查点，完成后自动在所选 Runner 启动。`,
    };
  }
  const name = firstSource ? deviceLabel(firstSource) : "源 Runner";
  return {
    kind: "needs_checkpoint_offline",
    sourceDeviceId: firstSource || undefined,
    sourceDeviceName: name,
    optionSuffix: ` · 缺检查点（${name} 离线）`,
    hint: `最新历史仅保存在离线设备 ${name} 上，请先让 ${name} 上线并保存检查点后再迁移到此 Runner。`,
  };
}
