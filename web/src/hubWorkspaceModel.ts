import type { Agent, DeviceInfo, RepoWorkspace } from "./api";
import type { Catalog } from "./ProjectWorkspaces";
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

export type Runtime = { deviceId: string; runtimeId: string; generation: number };
export type Failure = { reason: string; processState: string; message?: string };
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
export function candidateStatus(c: Candidate): "listening" | "stopped" | "new" {
  if (c.selected) return "listening";
  return c.lineageId ? "stopped" : "new";
}
export const candidateStatusNames = {
  listening: "监听中",
  stopped: "已停止监听",
  new: "未导入",
} as const;
export function candidateDir(cwd: string): string {
  return cwd.split(/[\\/]/).filter(Boolean).at(-1) || cwd;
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
  initializing: "初始化中，可在终端输入",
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
    if (!ids.has(v.state.parent?.lineageId ?? "") || !isForkParent(v.state.parent))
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
