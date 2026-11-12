import { useCallback, useEffect, useRef, useState } from "react";
import {
  ChevronDown,
  Folder,
  FolderGit2,
  Plus,
  RefreshCw,
  Play,
  Square,
  MessageSquare,
  Monitor,
  Save,
} from "lucide-react";
import {
  api,
  agentName,
  type Agent,
  type DeviceInfo,
  type Message,
  type RepoWorkspace,
} from "./api";
import { useLiveRefresh } from "./liveRefresh";
import DeviceDrawer from "./DeviceDrawer";
import TokenDrawer from "./TokenDrawer";
import HubLiveView from "./HubLiveView";
import HubChatView from "./HubChatView";
import LiveTerminal, { initialTerminalInputLock, type TerminalInputLock } from "./LiveTerminal";
import LiveSyncStatus from "./LiveSyncStatus";
import {
  checkpointStatus,
  emptyHistoryPosition,
  recoverySummary,
  type Checkpoint,
  type HistoryPosition,
  type RecoveryMap,
  type RecoveryTarget,
} from "./recoveryCheckpoint";
import CheckpointBranches from "./CheckpointBranches";
import HandoffPanel from "./HandoffPanel";
import { ProjectWorkspaces, type Catalog } from "./ProjectWorkspaces";
type Runtime = { deviceId: string; runtimeId: string; generation: number };
type Failure = { reason: string; processState: string; message?: string };
type Run = {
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
type Lease = {
  leaseId: string;
  copyId: string;
  mode: string;
  epoch: number;
  runtime: Runtime;
  expiresAt: string;
};

type State = {
  projectId?: string;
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

type View = {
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
type Candidate = {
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
function leaseMode(lease?: Lease): "observed" | "managed" | "none" {
  if (!lease || Date.parse(lease.expiresAt) <= Date.now()) return "none";
  return lease.mode === "managed"
    ? "managed"
    : lease.mode === "observed"
      ? "observed"
      : "none";
}
function LeaseBadge({ lease, holder }: { lease?: Lease; holder?: string }) {
  const mode = leaseMode(lease);
  return (
    <span className={`lease-badge lease-${mode}`}>
      <span className="lease-dot" aria-hidden />
      {mode === "managed"
        ? "执行租约"
        : mode === "observed"
          ? "观察租约"
          : "无有效租约"}
      {holder && mode !== "none" ? ` · ${holder}` : ""}
    </span>
  );
}
const states: Record<string, string> = {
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
function repoGroupKey(key: string) {
  return key.startsWith("local:hub:") ? "hub:new" : key || "";
}
function isForkParent(parent?: { kind?: string }): boolean {
  return !!parent && parent.kind !== "handoff";
}
function sessionTitle(v: View) {
  return isForkParent(v.state.parent)
    ? `分支 · ${v.title.replace(/（分支）$/, "")}`
    : v.title;
}
function parentKindLabel(parent: { kind?: string }): string {
  return parent.kind === "handoff" ? "交接" : "分支";
}
function orderSessionFamily(items: View[]) {
  const byId = new Map(items.map((v) => [v.id, v]));
  const ordered: View[] = [];
  const visited = new Set<string>();
  const visit = (v: View) => {
    if (visited.has(v.id)) return;
    visited.add(v.id);
    ordered.push(v);
    for (const child of items)
      if (
        isForkParent(child.state.parent) &&
        child.state.parent?.lineageId === v.id
      )
        visit(child);
  };
  for (const v of items)
    if (
      !byId.has(v.state.parent?.lineageId ?? "") ||
      !isForkParent(v.state.parent)
    )
      visit(v);
  for (const v of items) visit(v);
  return ordered;
}
function repositoryGroups(views: View[]) {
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
function repoLabel(key: string) {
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
const failure = (e: unknown) => {
  const text = e instanceof Error ? e.message : String(e);
  return text.includes("checkpoint_unverified")
    ? "上次启动被旧版恢复校验阻止，可以重新尝试恢复。"
    : text.includes("checkpoint_lag")
      ? "该 Runner 没有此会话的本地原生副本；请先上传覆盖当前历史头的检查点，或选择持有该副本的 Runner。"
      : text.includes("recovery_confirmation_required")
        ? "旧运行尚无停止证明，需要显式确认异常恢复。"
        : text.includes("fenced")
          ? "运行实例或租约已变化，请刷新后重新选择 Runner。"
          : text.includes("protocol_conflict")
            ? "会话状态已变化，或存在运行、预留及租约冲突，请刷新后重试。"
            : text;
};
export default function HubWorkspace({
  admin,
  onLogout,
}: {
  admin: boolean;
  onLogout: () => void;
}) {
  const [views, setViews] = useState<View[]>([]),
    [devices, setDevices] = useState<DeviceInfo[]>([]),
    [candidates, setCandidates] = useState<Candidate[]>([]);
  const [catalog, setCatalog] = useState<Catalog>({
      projects: {},
      workspaces: {},
    }),
    [projectId, setProjectId] = useState("");
  const [entry, setEntry] = useState<"hub" | "local">("hub"),
    [selected, setSelected] = useState(""),
    [device, setDevice] = useState(""),
    [target, setTarget] = useState(""),
    [workspaceMode, setWorkspaceMode] = useState("default"),
    [workspacePath, setWorkspacePath] = useState(""),
    [query, setQuery] = useState(""),
    [candidateQuery, setCandidateQuery] = useState("");
  const [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [loading, setLoading] = useState(true),
    [drawer, setDrawer] = useState(false),
    [tokensOpen, setTokensOpen] = useState(false),
    [creating, setCreating] = useState(false),
    [title, setTitle] = useState(""),
    [agent, setAgent] = useState<Agent>("claude"),
    // The conversation is the default reading surface; the terminal stays one
    // click away and keeps its own socket and input lease.
    [tab, setTab] = useState<"terminal" | "chat" | "history">("chat"),
    [diagnostics, setDiagnostics] = useState(false),
    [sessionDetails, setSessionDetails] = useState(false),
    [inputLock, setInputLock] = useState<TerminalInputLock>(() => initialTerminalInputLock(true)),
    [confirm, setConfirm] = useState(false),
    [removeArmed, setRemoveArmed] = useState(false),
    [collapsed, setCollapsed] = useState<Set<string>>(new Set());
  const [scanNotice, setScanNotice] = useState("");
  const scanNoticeTimer = useRef<number | undefined>(undefined);
  useEffect(
    () => () => {
      if (scanNoticeTimer.current) window.clearTimeout(scanNoticeTimer.current);
    },
    [],
  );
  const reload = useCallback(
    async (current: () => boolean) => {
      try {
        const v = await api<View[]>("/hub/sessions");
        if (!current()) return;
        setViews(v);
        if (admin) {
          const [ds, inv, projects] = await Promise.all([
            api<{ devices: DeviceInfo[] }>("/hub/devices"),
            api<{ candidates: Candidate[] }>("/hub/candidates"),
            api<Catalog>("/hub/projects"),
          ]);
          if (!current()) return;
          setDevices(ds.devices);
          setCandidates(inv.candidates);
          setCatalog({
            projects: projects.projects ?? {},
            workspaces: projects.workspaces ?? {},
          });
        }
        setError("");
      } catch (e) {
        if (current()) setError(failure(e));
      } finally {
        if (current()) setLoading(false);
      }
    },
    [admin],
  );
  useLiveRefresh(reload, "directory devices executions history");
  const v = views.find((v) => v.id === selected),
    run = v?.state.runs[v.state.currentRun ?? ""],
    lease = v?.state.lease;
  const activeTerminalRun = Boolean(
    run && ["running", "initializing"].includes(run.state),
  );
  useEffect(() => {
    setInputLock(initialTerminalInputLock(true));
  }, [selected, run?.id, activeTerminalRun]);
  const boundCopies = new Map(Object.entries(v?.state.deviceCopies ?? {}));
  // Imported sessions can be listening before their first managed binding.
  if (lease?.copyId && !boundCopies.has(lease.runtime.deviceId))
    boundCopies.set(lease.runtime.deviceId, lease.copyId);
  for (const c of candidates) {
    if (
      c.lineageId === v?.id &&
      c.selected &&
      c.present &&
      !boundCopies.has(c.deviceId)
    )
      boundCopies.set(c.deviceId, c.copyId || c.id);
  }
  const currentCopies = (v?.copies ?? []).filter(
    (c) => boundCopies.get(c.deviceId) === c.copyId,
  );
  const historicalCopies = (v?.copies ?? []).filter(
    (c) => boundCopies.get(c.deviceId) !== c.copyId,
  );
  useEffect(() => {
    setTarget("");
    setConfirm(false);
    setRemoveArmed(false);
    setTab("chat");
    setDiagnostics(false);
    setSessionDetails(false);
  }, [selected]);
  useEffect(() => {
    setWorkspaceMode("default");
    setWorkspacePath("");
  }, [selected, target]);
  const savedPath = v?.state.deviceWorkspaces?.[target];
  const nativePath = candidates.find(
    (c) => c.deviceId === target && c.lineageId === selected && c.present,
  )?.cwd;
  const project = catalog.projects[v?.state.projectId ?? ""];
  const projectDefault = catalog.workspaces[project?.defaults[target] ?? ""];
  const boundWorkspace =
    catalog.workspaces[v?.state.workspaceBindings?.[target] ?? ""];
  const knownPath =
    boundWorkspace?.path || projectDefault?.path || savedPath || nativePath;
  const manualWorkspace = workspaceMode === "manual";
  const missingPath = manualWorkspace && !workspacePath.trim();
  const createID = useRef(`hub-${crypto.randomUUID()}`);
  const act = async (
    action: string,
    recovery = false,
    checkpointId?: string,
    runId?: string,
    extra: Record<string, unknown> = {},
  ) => {
    if (!v) return;
    setBusy(true);
    setError("");
    try {
      const result = await api<{ id?: string }>(
        `/hub/sessions/${encodeURIComponent(v.id)}/commands`,
        "POST",
        {
          action,
          deviceId: target,
          requestId:
            action === "fork"
              ? `hub-${crypto.randomUUID()}`
              : crypto.randomUUID(),
          recoveryConfirmed: recovery,
          ...(action === "start" && manualWorkspace
            ? { workspacePath: workspacePath.trim() }
            : {}),
          ...(action === "start" &&
          !manualWorkspace &&
          (workspaceMode === "auto" || !knownPath)
            ? { createWorkspace: true }
            : {}),
          checkpointId,
          runId,
          ...(action === "start" && project
            ? {
                workspaceMode:
                  workspaceMode === "worktree"
                    ? "worktree"
                    : workspaceMode === "project-default"
                      ? "default"
                      : workspaceMode.startsWith("workspace:")
                        ? "existing"
                        : "bound",
                ...(workspaceMode.startsWith("workspace:")
                  ? {
                      workspaceId: workspaceMode.slice(10),
                      createWorkspace: false,
                    }
                  : {}),
                ...(workspaceMode === "project-default"
                  ? { createWorkspace: !projectDefault }
                  : {}),
              }
            : {}),
          ...extra,
        },
      );
      if ((action === "fork" || action === "branch_promote") && result.id)
        setSelected(result.id);
      await reload(() => true);
    } catch (e) {
      setError(failure(e));
    } finally {
      setBusy(false);
    }
  };
  const remove = async () => {
    if (!v) return;
    setBusy(true);
    setError("");
    try {
      await api(`/hub/sessions/${encodeURIComponent(v.id)}`, "DELETE");
      setSelected("");
      setRemoveArmed(false);
      await reload(() => true);
    } catch (e) {
      setError(
        `删除失败：${failure(e)}。请先停止运行、取消待启动任务，并删除其分支会话。`,
      );
    } finally {
      setBusy(false);
    }
  };
  const create = async () => {
    setBusy(true);
    try {
      const id = createID.current;
      await api("/hub/sessions", "POST", { id, title, agent });
      setSelected(id);
      setEntry("hub");
      setCreating(false);
      setTitle("");
      createID.current = `hub-${crypto.randomUUID()}`;
      await reload(() => true);
    } catch (e) {
      setError(failure(e));
    } finally {
      setBusy(false);
    }
  };
  const toggle = async (c: Candidate) => {
    setBusy(true);
    try {
      await api("/hub/listening", "POST", {
        deviceId: c.deviceId,
        id: c.id,
        selected: !c.selected,
      });
      await reload(() => true);
    } catch (e) {
      setError(failure(e));
    } finally {
      setBusy(false);
    }
  };
  const refresh = async () => {
    setBusy(true);
    setScanNotice("");
    if (scanNoticeTimer.current) window.clearTimeout(scanNoticeTimer.current);
    try {
      if (admin) {
        await api("/hub/scan", "POST", {
          deviceId: entry === "local" ? device : "",
        });
        // The Runner scans asynchronously; give it a moment so the reload sees
        // the new candidates instead of the previous snapshot.
        await new Promise((resolve) => window.setTimeout(resolve, 1500));
        setScanNotice(
          "已请求 Runner 扫描；新会话会出现在候选列表，列表可能需要几秒后刷新。",
        );
      } else {
        setScanNotice("已刷新。");
      }
      scanNoticeTimer.current = window.setTimeout(
        () => setScanNotice(""),
        6000,
      );
      await reload(() => true);
    } catch (e) {
      setError(failure(e));
    } finally {
      setBusy(false);
    }
  };
  const unknown = Object.values(v?.state.runs ?? {}).some(
    (r) => r.state === "stop_unknown",
  );
  const checkpointRequest = v?.state.checkpointRequest;
  const checkpointFailed = checkpointRequest?.stage === "FAILED";
  const stoppedOnSource =
    run?.state === "stopped" &&
    !!run.evidence &&
    run.copyId === lease?.copyId &&
    run.runtime.deviceId === lease.runtime.deviceId;
  const observedNative = lease?.mode === "observed" && !stoppedOnSource;
  const workspaceCheckpoint = !observedNative && v?.repoKey.startsWith("git:");
  const checkpointList = Object.entries(v?.state.checkpoints ?? {})
    .map(([id, cp]) => ({
      id,
      ...cp,
      status: checkpointStatus(
        cp,
        id,
        v?.state.recovery,
        v?.state.historyHead ?? emptyHistoryPosition,
      ),
    }))
    .sort(
      (a, b) =>
        b.coversThrough.recordCount - a.coversThrough.recordCount ||
        (b.savedAt ?? "").localeCompare(a.savedAt ?? ""),
    );
  // Selection and summaries use the derived status, never the immutable raw label.
  // A restore attempt names the attempt hint; only the proof hint earns the verified badge.
  const restorableId = v?.state.restorable
    ? v.state.restorableCheckpoint
    : undefined;
  const latestCheckpoint = checkpointList.find(
    (cp) =>
      !cp.archived &&
      (cp.recoverability === "verified" || cp.recoverability === "partial"),
  );
  const readyCheckpoint =
    v && v.state.recoverable && v.state.recoverableCheckpoint
      ? checkpointList.find(
          (cp) =>
            cp.id === v.state.recoverableCheckpoint &&
            cp.status.key === "recoverable",
        )
      : undefined;
  const checkpointSourceOffline =
    latestCheckpoint?.workspace &&
    devices.some(
      (d) => d.id === latestCheckpoint.claim?.runtime.deviceId && !d.online,
    );
  const live =
    run &&
    ["running", "starting", "initializing", "stopping"].includes(run.state);
  const pending = run?.state === "pending";
  // A persisted failure may refer to the former native-proof requirement or an older head.
  const startFailure =
    run?.failure?.message?.includes("checkpoint_lag") && v?.state.restorable
      ? "检查点已覆盖最新历史，可以重新尝试恢复。"
      : run?.failure?.message;
  const failureText = startFailure
    ? failure(startFailure)
    : run?.failure
      ? `启动未完成：${run.failure.reason}`
      : "";
  const deviceName = (id?: string) =>
    devices.find((d) => d.id === id)?.name || id || "未选择";
  // Target detail stays summary-only: device and runtime generation, no paths,
  // copy native keys, evidence IDs, nonces or raw verifier output.
  const targetDetail = (targets?: RecoveryTarget[]) =>
    targets?.length
      ? targets
          .map(
            (target) =>
              `${deviceName(target.runtime.deviceId)} · 第 ${target.runtime.generation} 代`,
          )
          .join("、")
      : "";
  const candidateText = candidateQuery.trim().toLowerCase();
  const filteredCandidates = candidates.filter((c) => {
    if (device && c.deviceId !== device) return false;
    if (!candidateText) return true;
    return `${c.title} ${c.nativeKey} ${c.cwd} ${c.id} ${deviceName(c.deviceId)} ${agentName(c.agent)}`
      .toLowerCase()
      .includes(candidateText);
  });
  // Resolve names before search so a fork-only result keeps its project name.
  const viewGroups = repositoryGroups(views);
  if (Object.keys(catalog.projects).length) {
    viewGroups.clear();
    for (const item of views) {
      const p = catalog.projects[item.state.projectId ?? ""];
      const key = p?.id ?? repoGroupKey(item.repoKey);
      const g = viewGroups.get(key);
      if (g) g.items.push(item);
      else
        viewGroups.set(key, {
          label: p?.name ?? repoLabel(item.repoKey),
          items: [item],
        });
    }
  }
  for (const [key, group] of viewGroups) {
    group.items = group.items.filter((v) =>
      `${group.label} ${key} ${v.title} ${v.id} ${v.repoKey} ${v.workspace?.cwd ?? ""} ${deviceName(v.workspace?.deviceId)}`
        .toLowerCase()
        .includes(query.toLowerCase()),
    );
    if (group.items.length === 0) viewGroups.delete(key);
  }
  return (
    <div className="hub-app">
      <aside className="hub-sidebar">
        <h1>
          <FolderGit2 size={21} />
          AgentRepo
        </h1>
        <nav aria-label="会话来源">
          <button
            className={entry === "hub" ? "selected" : ""}
            onClick={() => setEntry("hub")}
          >
            <MessageSquare size={17} />
            会话 <span>{views.length}</span>
          </button>
          {admin && (
            <button
              className={entry === "local" ? "selected" : ""}
              onClick={() => setEntry("local")}
            >
              <Monitor size={17} />
              Runner 本地会话
            </button>
          )}
        </nav>
        {entry === "hub" && (
          <>
            <button onClick={() => setCreating(true)} disabled={!admin}>
              <Plus size={16} />
              新建会话
            </button>
            <input
              aria-label="搜索会话"
              placeholder="搜索标题或会话 ID"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
            />
            <div className="hub-session-list">
              {viewGroups.size === 0 && (
                <p className="hub-list-empty">没有匹配的会话。</p>
              )}
              {[...viewGroups.entries()].map(([key, { label, items }]) => {
                const folded = !query && collapsed.has(key);
                const hint = key === "hub:new" ? label : key || label;
                const git = key.startsWith("git:");
                return (
                  <section
                    className="hub-project-group"
                    key={key}
                    aria-label={`仓库 ${label}`}
                  >
                    <button
                      type="button"
                      className="hub-project-heading"
                      aria-expanded={!folded}
                      aria-label={`${folded ? "展开" : "折叠"}仓库 ${label}`}
                      title={hint}
                      onClick={() =>
                        setCollapsed((previous) => {
                          const next = new Set(previous);
                          if (next.has(key)) next.delete(key);
                          else next.add(key);
                          return next;
                        })
                      }
                    >
                      <ChevronDown
                        size={13}
                        className={folded ? "folded" : ""}
                        aria-hidden
                      />
                      {git ? (
                        <FolderGit2 size={14} aria-hidden />
                      ) : (
                        <Folder size={14} aria-hidden />
                      )}
                      <span className="hub-project-name">{label}</span>
                      <span className="hub-project-count">{items.length}</span>
                    </button>
                    {catalog.projects[key] && (
                      <button
                        className="hub-project-overview-link"
                        onClick={() => {
                          setProjectId(key);
                          setCreating(false);
                        }}
                      >
                        项目概览与工作区
                      </button>
                    )}
                    {!folded &&
                      orderSessionFamily(items).map((v) => (
                        <button
                          type="button"
                          className={`hub-session-button lease-${leaseMode(v.state.lease)}${selected === v.id ? " selected" : ""}`}
                          data-lease-mode={leaseMode(v.state.lease)}
                          key={v.id}
                          onClick={() => {
                            setSelected(v.id);
                            setProjectId("");
                            setCreating(false);
                          }}
                        >
                          <strong>{sessionTitle(v)}</strong>
                          {!!v.branches?.length && (
                            <small>
                              {v.branches.length} 个检查点分支待处理
                            </small>
                          )}
                          {v.state.parent ? (
                            <small
                              className="hub-session-relation"
                              title={
                                views.find(
                                  (p) => p.id === v.state.parent?.lineageId,
                                )?.title ?? v.state.parent.lineageId
                              }
                            >
                              {parentKindLabel(v.state.parent)}自：
                              {views.find(
                                (p) => p.id === v.state.parent?.lineageId,
                              )?.title ?? v.state.parent.lineageId}
                            </small>
                          ) : views.some(
                              (c) =>
                                isForkParent(c.state.parent) &&
                                c.state.parent?.lineageId === v.id,
                            ) ? (
                            <small>
                              原会话 ·{" "}
                              {
                                views.filter(
                                  (c) =>
                                    isForkParent(c.state.parent) &&
                                    c.state.parent?.lineageId === v.id,
                                ).length
                              }{" "}
                              个分支
                            </small>
                          ) : null}
                          <LeaseBadge
                            lease={v.state.lease}
                            holder={deviceName(v.state.lease?.runtime.deviceId)}
                          />
                          <small>
                            {agentName(v.agent)} ·{" "}
                            {states[
                              v.state.runs[v.state.currentRun ?? ""]?.state
                            ] ?? "未运行"}
                          </small>
                        </button>
                      ))}
                  </section>
                );
              })}
            </div>
          </>
        )}
        <p className="hub-sidebar-note">
          Hub 保存会话与历史，Runner 负责目录、原生副本和执行。
        </p>
      </aside>
      <main className="hub-main">
        <header className="hub-toolbar">
          <span>Hub</span>
          {admin && (
            <button
              onClick={() => {
                setTokensOpen(false);
                setDrawer(true);
              }}
            >
              设备
            </button>
          )}
          {admin && (
            <button
              onClick={() => {
                setDrawer(false);
                setTokensOpen(true);
              }}
            >
              访问令牌
            </button>
          )}
          <button onClick={onLogout}>退出</button>
          <button
            type="button"
            aria-label="刷新会话并扫描 Runner 新会话"
            title="刷新会话，并让 Runner 扫描本地新会话"
            disabled={busy}
            onClick={() => void refresh()}
          >
            <RefreshCw
              size={16}
              className={busy ? "refreshing" : ""}
              aria-hidden
            />
            {busy ? "扫描中…" : "刷新/扫描"}
          </button>
        </header>
        <div className="hub-content">
          {scanNotice && (
            <p className="panel-hint hub-scan-notice" role="status">
              {scanNotice}
            </p>
          )}
          {error && (
            <p className="banner error" role="alert">
              {error}
            </p>
          )}
          {entry === "local" ? (
            <>
              <h2>Runner 本地会话</h2>
              <p className="panel-hint">
                发现不等于导入。选中会话后，Runner
                会导入并持续推送后续变化；停止监听会保留Hub 历史和本地文件。
                新会话创建后，点击右上角“刷新/扫描”让 Runner 重新发现。
              </p>
              <label>
                Runner
                <select
                  value={device}
                  onChange={(e) => setDevice(e.target.value)}
                >
                  <option value="">全部 Runner</option>
                  {devices.map((d) => (
                    <option key={d.id} value={d.id}>
                      {d.name || d.id}
                      {d.online ? " · 在线" : " · 离线"}
                    </option>
                  ))}
                </select>
              </label>
              <label className="hub-candidate-search">
                搜索本地会话
                <input
                  aria-label="搜索本地会话"
                  placeholder="搜索标题、路径或会话 ID"
                  value={candidateQuery}
                  onChange={(e) => setCandidateQuery(e.target.value)}
                />
              </label>
              <div className="hub-candidates">
                {filteredCandidates.map((c) => (
                  <article key={`${c.deviceId}:${c.id}`}>
                    <div>
                      <strong>{c.title || c.nativeKey}</strong>
                      <p>
                        {agentName(c.agent)} · {deviceName(c.deviceId)}
                        {!c.present && " · 本地暂未发现"}
                      </p>
                      <p>{c.cwd}</p>
                      <small>
                        {c.selected
                          ? `已选中 · 已同步 ${c.syncedRecords ?? 0} 条记录 · Runner 持续推送`
                          : "未导入"}
                      </small>
                    </div>
                    <button
                      disabled={busy || (!c.present && !c.selected)}
                      onClick={() => void toggle(c)}
                    >
                      {c.selected ? "停止监听" : "导入并监听"}
                    </button>
                    {c.lineageId && (
                      <button
                        onClick={() => {
                          setSelected(c.lineageId!);
                          setEntry("hub");
                        }}
                      >
                        查看会话
                      </button>
                    )}
                  </article>
                ))}
                {!candidates.length && (
                  <p className="panel-hint">
                    Runner 接入并完成发现后，本地候选会话会显示在这里。
                    新建会话后请点击右上角“刷新/扫描”。
                  </p>
                )}
                {candidates.length > 0 && !filteredCandidates.length && (
                  <p className="panel-hint">没有匹配的本地会话。</p>
                )}
              </div>
            </>
          ) : creating ? (
            <form
              className="hub-create"
              onSubmit={(e) => {
                e.preventDefault();
                void create();
              }}
            >
              <h2>新建会话</h2>
              <label>
                标题
                <input
                  value={title}
                  onChange={(e) => setTitle(e.target.value)}
                  maxLength={200}
                  placeholder="新会话"
                />
              </label>
              <label>
                Agent
                <select
                  value={agent}
                  onChange={(e) => setAgent(e.target.value as Agent)}
                >
                  <option value="claude">Claude Code</option>
                  <option value="codex">Codex</option>
                </select>
              </label>
              <p className="panel-hint">
                先保存到 Hub，随后选择 Runner 执行。工作目录由 Runner 自动准备。
              </p>
              <button className="primary" disabled={busy}>
                创建会话
              </button>
              <button type="button" onClick={() => setCreating(false)}>
                取消
              </button>
            </form>
          ) : projectId && catalog.projects[projectId] ? (
            <ProjectWorkspaces
              key={projectId}
              project={catalog.projects[projectId]}
              catalog={catalog}
              devices={devices}
              sessions={views.filter((s) => s.state.projectId === projectId)}
              admin={admin}
              onSession={(id) => {
                setSelected(id);
                setProjectId("");
              }}
              onChanged={() => reload(() => true)}
            />
          ) : v ? (
            <>
              <div className="hub-title">
                <span className={`agent-badge ${v.agent}`}>
                  {agentName(v.agent)}
                </span>
                <h2>{sessionTitle(v)}</h2>
              </div>
              <p className="hub-id">{v.id}</p>
              {v.state.parent && (
                <p className="hub-parent">
                  {parentKindLabel(v.state.parent)}来源：
                  {views.find((p) => p.id === v.state.parent?.lineageId)
                    ?.title ?? v.state.parent.lineageId}
                  {views.some((p) => p.id === v.state.parent?.lineageId) && (
                    <button
                      type="button"
                      onClick={() => {
                        setSelected(v.state.parent!.lineageId);
                        setCreating(false);
                      }}
                    >
                      查看来源会话
                    </button>
                  )}
                </p>
              )}
              <div className="panel-tabs">
                <button
                  aria-pressed={tab === "terminal"}
                  onClick={() => setTab("terminal")}
                >
                  终端
                </button>
                <button
                  aria-pressed={tab === "history"}
                  onClick={() => setTab("history")}
                >
                  历史
                </button>
                <button
                  aria-pressed={tab === "chat"}
                  onClick={() => setTab("chat")}
                >
                  对话
                </button>
              </div>
              <section className="hub-run">
                <strong>
                  {run
                    ? `${deviceName(run.runtime.deviceId)} · ${states[run.state] ?? run.state}`
                    : "尚未启动"}
                </strong>
                {run?.worktree && run.worktree.status !== "removed" && (
                  <p className="panel-hint">
                    会话工作区：<code>{run.worktree.path}</code>
                  </p>
                )}
                {pending && <p role="status">等待 Runner 准备目录与原生会话</p>}
                {failureText && (
                  <p className="banner error" role="alert">
                    {failureText}
                    {failureText.includes("运行实例或租约") && (
                      <button type="button" onClick={() => setDrawer(true)}>
                        确认接管 Runner
                      </button>
                    )}
                  </p>
                )}
                {run?.abortIntegration && (
                  <p role="status">
                    {run.abortIntegration === "pending"
                      ? "等待 Runner 安全撤销本次准备"
                      : run.abortMessage}
                  </p>
                )}
                {admin &&
                  run?.integration?.status === "conflict" &&
                  ["stopped", "not_started"].includes(run.state) &&
                  !run.abortIntegration && (
                    <button
                      disabled={busy}
                      onClick={() =>
                        void act("abort_merge", false, undefined, run.id)
                      }
                    >
                      撤销本次未完成的合并
                    </button>
                  )}
                {run?.integration && (
                  <div className="integration-result" role="status">
                    <strong>{run.integration.message}</strong>
                    <small>
                      本次尝试：{new Date(run.integration.at).toLocaleString()}
                      ；后续冲突处理由会话或用户完成。
                    </small>
                    {!!run.integration.conflicts?.length && (
                      <details>
                        <summary>
                          本次冲突文件（{run.integration.conflicts.length}）
                        </summary>
                        <ul>
                          {run.integration.conflicts.map((f) => (
                            <li key={f}>
                              <code>{f}</code>
                            </li>
                          ))}
                        </ul>
                      </details>
                    )}
                    {!live && !pending && <p>当前会话尚未运行。</p>}
                  </div>
                )}
                {admin &&
                  run?.integration &&
                  ["conflict", "refused", "interrupted"].includes(
                    run.integration.status,
                  ) && (
                    <div className="worktree-alternative">
                      <p>
                        可在会话中处理，也可改用独立
                        worktree；新工作树不携带此目录的未提交修改。
                      </p>
                      {live || pending ? (
                        <p>
                          先点击“停止运行”，确认停止后即可创建独立 worktree。
                        </p>
                      ) : (
                        <button
                          disabled={
                            busy ||
                            !["stopped", "not_started"].includes(run.state)
                          }
                          onClick={() =>
                            void act("start", false, undefined, undefined, {
                              deviceId: run.runtime.deviceId,
                              workspaceMode: "worktree",
                              sourceRunId: run.id,
                              createWorkspace: false,
                            })
                          }
                        >
                          从本次来源创建独立 worktree 并启动
                        </button>
                      )}
                    </div>
                  )}
                {admin && (live || pending) ? (
                  <button
                    disabled={busy || run.state === "stopping"}
                    onClick={() => void act("stop")}
                  >
                    <Square size={14} />
                    {pending ? "取消启动" : "停止运行"}
                  </button>
                ) : (
                  admin && (
                    <div className="hub-start">
                      <label>
                        执行 Runner
                        <select
                          aria-label="执行 Runner"
                          value={target}
                          onChange={(e) => setTarget(e.target.value)}
                          disabled={busy}
                        >
                          <option value="">选择执行位置</option>
                          {devices.map((d) => (
                            <option
                              key={d.id}
                              value={d.id}
                              disabled={
                                !d.online ||
                                d.status === "revoked" ||
                                (d.os !== "windows" && d.os !== "linux")
                              }
                            >
                              {d.name || d.id}
                              {!d.online
                                ? " · 离线"
                                : d.os !== "windows" && d.os !== "linux"
                                  ? " · 暂不支持受管执行"
                                  : ""}
                            </option>
                          ))}
                        </select>
                      </label>
                      {target && (
                        <>
                          <label>
                            会话工作区
                            <select
                              value={
                                workspaceMode === "default" && !knownPath
                                  ? "auto"
                                  : workspaceMode
                              }
                              onChange={(e) => setWorkspaceMode(e.target.value)}
                              disabled={busy}
                            >
                              {knownPath && (
                                <option value="default">
                                  使用已记录的目录 · {knownPath}
                                </option>
                              )}
                              {project && (
                                <option value="project-default">
                                  沿用项目默认
                                  {projectDefault
                                    ? ` · ${projectDefault.path}`
                                    : " · 首次自动创建"}
                                </option>
                              )}
                              {Object.values(catalog.workspaces)
                                .filter(
                                  (w) =>
                                    w.projectId === project?.id &&
                                    w.deviceId === target,
                                )
                                .map((w) => (
                                  <option
                                    key={w.id}
                                    value={`workspace:${w.id}`}
                                  >
                                    已有工作区 · {w.path}
                                  </option>
                                ))}
                              {project &&
                                v.state.checkpoints?.[
                                  v.state.restorableCheckpoint ?? ""
                                ]?.workspace && (
                                  <option value="worktree">
                                    创建独立 worktree
                                  </option>
                                )}
                              <option value="auto">自动创建工作区</option>
                              <option value="manual">选择已有本地仓库</option>
                            </select>
                          </label>
                          {manualWorkspace && (
                            <label>
                              {deviceName(target)} 上的仓库绝对路径
                              <input
                                value={workspacePath}
                                onChange={(e) =>
                                  setWorkspacePath(e.target.value)
                                }
                                list="runner-workspace-paths"
                                disabled={busy}
                              />
                              <datalist id="runner-workspace-paths">
                                {[
                                  ...new Set(
                                    candidates
                                      .filter(
                                        (c) =>
                                          c.deviceId === target &&
                                          c.present &&
                                          c.cwd,
                                      )
                                      .map((c) => c.cwd),
                                  ),
                                ].map((path) => (
                                  <option key={path} value={path} />
                                ))}
                              </datalist>
                            </label>
                          )}
                        </>
                      )}
                      <button
                        className="primary"
                        disabled={busy || !target || unknown || missingPath}
                        onClick={() => void act("start")}
                      >
                        <Play size={15} />
                        在所选 Runner 启动
                      </button>
                      {project && (
                        <p className="panel-hint">
                          默认值仅适用于此项目与
                          Runner。允许共享目录，但不推荐多个会话同时使用，建议独立
                          worktree。
                        </p>
                      )}
                    </div>
                  )
                )}
                {run?.state === "stopped" && (
                  <p className="panel-hint">
                    运行已停止。可以选择另一台 Runner
                    继续同一个会话，原副本与历史保留。
                  </p>
                )}
                {unknown && admin && (
                  <details>
                    <summary>异常恢复</summary>
                    <p>
                      旧 Runner
                      可能仍在执行。恢复不会证明旧进程已停止；检查点仍必须覆盖
                      Hub 历史头。
                    </p>
                    <label>
                      <input
                        type="checkbox"
                        checked={confirm}
                        onChange={(e) => setConfirm(e.target.checked)}
                      />
                      我确认接受旧执行者可能仍存在及外部副作用重复的风险
                    </label>
                    <button
                      disabled={busy || !confirm || !target || missingPath}
                      onClick={() => void act("start", true)}
                    >
                      确认恢复到所选 Runner
                    </button>
                  </details>
                )}
              </section>
              {/* Session management stays collapsed so the conversation keeps the
                  reading space; nothing here is needed to read or send. The open
                  state is React-owned so switching sessions resets it without
                  remounting the panel (a per-session key on this element made
                  React append a duplicate copy on every re-render). */}
              <details className="hub-chat-session-details" open={sessionDetails}>
                <summary
                  onClick={(event) => {
                    event.preventDefault();
                    setSessionDetails(!sessionDetails);
                  }}
                >会话管理与恢复详情</summary>
                {admin && (
                  <HandoffPanel
                    admin={admin}
                    sessionId={v.id}
                    sourceAgent={v.agent}
                    projectId={v.state.projectId ?? ""}
                    devices={devices}
                    candidates={candidates}
                    workspaces={catalog.workspaces}
                    workspaceDefaults={
                      v.state.projectId
                        ? catalog.projects[v.state.projectId]?.defaults
                        : undefined
                    }
                    onOpenSession={(id) => {
                      setSelected(id);
                      setCreating(false);
                    }}
                  />
                )}
                {admin &&
                  startFailure?.includes("checkpoint_lag") &&
                  !restorableId &&
                  latestCheckpoint && (
                    <p className="panel-hint">
                      原会话及其最新历史会保留。
                      <button disabled={busy} onClick={() => void act("fork")}>
                        从最新可恢复检查点创建分支
                      </button>
                    </p>
                  )}
                <section className="session-lease" aria-label="会话租约">
                  <strong>会话租约</strong>
                  <p>
                    <LeaseBadge
                      lease={lease}
                      holder={deviceName(lease?.runtime.deviceId)}
                    />
                  </p>
                  {lease && (
                    <dl>
                      <div>
                        <dt>租约轮次</dt>
                        <dd>{lease.epoch}</dd>
                      </div>
                      <div>
                        <dt>到期时间（上次同步）</dt>
                        <dd>
                          {new Date(lease.expiresAt).toLocaleString("zh-CN")}
                        </dd>
                      </div>
                      <div>
                        <dt>租约 ID</dt>
                        <dd>{lease.leaseId}</dd>
                      </div>
                    </dl>
                  )}
                  <p>
                    监听中的 Runner
                    持有观察租约，负责推送更新；受管启动成功后升级为执行租约。租约过期不代表进程已经停止。
                  </p>
                  <p>
                    跨 Runner 恢复：
                    {v.state.historyHead.recordCount === 0 &&
                    v.copies.length === 0
                      ? "首次执行无需恢复包"
                      : readyCheckpoint
                        ? "有覆盖当前历史头的已验证快照；启动或交接仍由服务端按目标 Runner 授权"
                        : "恢复材料未齐备；不能用旧包强行续写"}
                  </p>
                  {v.state.historyGap && <p>此分支带有历史缺口标记。</p>}
                </section>
                <CheckpointBranches
                  branches={(v.branches ?? []).map((branch) => ({
                    id: branch.id,
                    source: deviceName(branch.deviceId),
                    createdAt: branch.createdAt,
                    records: branch.head.recordCount,
                    baseRecords: branch.base.recordCount,
                    checkpointLabel: branch.checkpoint
                      ? checkpointStatus(
                          branch.checkpoint,
                          "",
                          undefined,
                          branch.head,
                        ).label
                      : "恢复检查点尚未保存",
                    savedRecords: branch.checkpoint?.coversThrough.recordCount,
                    hasCode: !!branch.checkpoint?.workspace,
                    saving:
                      !!branch.progress && branch.progress.stage !== "FAILED",
                    detail: branch.progress?.detail,
                  }))}
                  admin={admin}
                  busy={busy}
                  onAction={(action, branchId) =>
                    act(action, false, undefined, undefined, { branchId })
                  }
                />
                {(admin || checkpointList.length > 0) && (
                  <section
                    className="session-checkpoint"
                    aria-label="原生检查点"
                  >
                    <strong>
                      {workspaceCheckpoint ? "代码与会话检查点" : "原生检查点"}
                    </strong>
                    {admin && (
                      <>
                        <p>
                          {observedNative
                            ? "Runner 正在监听这个会话。手动保存会采集原生会话文件和对应历史；保存 Git 工作区需要由 Runner 受管运行。"
                            : workspaceCheckpoint
                              ? "Runner 在受管回合结束、写入静止后保存代码和会话。跟踪文件与未被 Git 忽略的新文件会推送到该仓库的检查点引用。"
                              : "Runner 会保存原生会话文件和对应历史。写入期间会等待可用的采集边界。"}
                        </p>
                        <button
                          disabled={
                            busy ||
                            (!!checkpointRequest && !checkpointFailed) ||
                            (!v.copies.length &&
                              v.state.historyHead.recordCount === 0)
                          }
                          onClick={() => void act("checkpoint")}
                        >
                          <Save size={14} />
                          {checkpointFailed
                            ? "重试保存"
                            : checkpointRequest
                              ? "等待 Runner 保存"
                              : workspaceCheckpoint
                                ? "保存代码与会话检查点"
                                : "保存原生检查点"}
                        </button>
                        {checkpointRequest && (
                          <p role="status">
                            {checkpointFailed
                              ? `本次保存未完成。${checkpointRequest.detail ?? ""}`
                              : checkpointRequest.stage === "UPLOADING"
                                ? "正在上传检查点。"
                                : `已请求保存，等待 ${checkpointRequest.deviceId ? deviceName(checkpointRequest.deviceId) : "在线 Runner"} 上传。`}
                          </p>
                        )}
                      </>
                    )}
                    <p className="checkpoint-summary">
                      {restorableId && latestCheckpoint
                        ? `可尝试恢复的检查点覆盖第 ${latestCheckpoint.coversThrough.recordCount} 条记录（${
                            latestCheckpoint.captureMode === "live"
                              ? "运行中保存"
                              : "停止后保存"
                          }）。`
                        : checkpointList.length > 0
                          ? "没有覆盖当前历史头的可恢复检查点；启动或交接仍由服务端校验。"
                          : "还没有已上传的原生检查点。"}
                    </p>
                    {checkpointSourceOffline && (
                      <p>
                        源设备已离线。可恢复范围以最后确认的检查点为准，离线后的本地修改尚无法核实。
                      </p>
                    )}
                    {v.state.checkpointSync && !checkpointRequest && (
                      <p>
                        {deviceName(v.state.checkpointSync.deviceId)} ·{" "}
                        {v.state.checkpointSync.detail}（
                        {new Date(
                          v.state.checkpointSync.createdAt,
                        ).toLocaleTimeString()}
                        ）
                      </p>
                    )}
                    {checkpointList.length > 0 && (
                      <details className="checkpoint-list">
                        <summary>查看检查点（{checkpointList.length}）</summary>
                        <ul>
                          {checkpointList.map((cp) => {
                            const hint = v.state.recovery?.[cp.id];
                            const evidence = recoverySummary(cp.status);
                            const targets = targetDetail(hint?.targets);
                            return (
                              <li
                                key={cp.id}
                                className={`checkpoint-${cp.status.key}`}
                                data-checkpoint-id={cp.id}
                                data-checkpoint-status={cp.status.key}
                                data-evidence-count={cp.status.evidenceCount}
                                data-target-count={cp.status.targetCount}
                              >
                                <span>
                                  第 {cp.coversThrough.recordCount} 条记录
                                </span>
                                <span>
                                  {cp.captureMode === "live"
                                    ? "运行中保存"
                                    : "停止后保存"}
                                </span>
                                <span
                                  className={`checkpoint-badge checkpoint-${cp.status.key}`}
                                >
                                  {cp.status.label}
                                </span>
                                {evidence && (
                                  <span
                                    className="checkpoint-evidence"
                                    title={
                                      targets
                                        ? `验证目标：${targets}`
                                        : undefined
                                    }
                                  >
                                    {evidence}
                                  </span>
                                )}
                                {readyCheckpoint?.id === cp.id && (
                                  <span className="checkpoint-current">
                                    当前已验证快照
                                  </span>
                                )}
                                {cp.workspace && (
                                  <details>
                                    <summary>
                                      代码快照{" "}
                                      {cp.workspace.commit.slice(0, 12)}
                                    </summary>
                                    <p>
                                      从 {cp.workspace.remote}{" "}
                                      恢复到独立工作区。恢复文件内容，原 HEAD
                                      和暂存划分不会还原。WIP
                                      的构建、测试和本机依赖需另行验证。
                                    </p>
                                    <p>
                                      代码树{" "}
                                      {(
                                        cp.workspace.codeBytes / 1024
                                      ).toLocaleString(undefined, {
                                        maximumFractionDigits: 1,
                                      })}{" "}
                                      KiB · 原生文件脱敏{" "}
                                      {cp.workspace.redactions ?? 0} 处 ·
                                      手动清理
                                    </p>
                                    <p>
                                      {cp.savedAt &&
                                        new Date(
                                          cp.savedAt,
                                        ).toLocaleString()}{" "}
                                      ·{" "}
                                      {cp.id === restorableId
                                        ? "当前恢复点受保护"
                                        : "历史版本"}
                                    </p>
                                    <p>
                                      纳入的新文件：
                                      {cp.workspace.included?.join("、") ||
                                        "无"}
                                    </p>
                                    <p>
                                      Git 忽略：
                                      {cp.workspace.excluded?.join("、") ||
                                        "无"}
                                    </p>
                                    {admin &&
                                      !cp.archived &&
                                      (cp.recoverability === "verified" ||
                                        cp.recoverability === "partial") && (
                                        <button
                                          disabled={busy || !!unknown}
                                          onClick={() =>
                                            void act("fork", false, cp.id)
                                          }
                                        >
                                          从此版本创建会话
                                        </button>
                                      )}
                                    {admin &&
                                      (cp.recoverability === "verified" ||
                                        cp.recoverability === "partial") &&
                                      cp.id !== restorableId &&
                                      cp.id !==
                                        v.state.recoverableCheckpoint && (
                                        <button
                                          disabled={busy}
                                          onClick={() => {
                                            if (
                                              window.confirm(
                                                "删除这个检查点及其 Git 引用？",
                                              )
                                            )
                                              void act(
                                                "discard_checkpoint",
                                                false,
                                                cp.id,
                                              );
                                          }}
                                        >
                                          清理此版本
                                        </button>
                                      )}
                                  </details>
                                )}
                                {cp.id === restorableId && (
                                  <span className="checkpoint-current">
                                    当前恢复点
                                  </span>
                                )}
                              </li>
                            );
                          })}
                        </ul>
                        <p className="panel-hint">
                          “已验证快照”表示服务端有覆盖该位置的证据，不等于最终启动或交接就绪；实际执行仍由服务端按目标
                          Runner 校验。
                        </p>
                      </details>
                    )}
                  </section>
                )}
                {/* Raw projection records are a diagnostic surface, not the
                    conversation: they page from the oldest record and mount only
                    once this section is opened. The open state is React-owned so
                    the mount is deterministic and does not depend on the
                    non-bubbling `toggle` event. */}
                <details
                  className="hub-diagnostics"
                  data-testid="hub-diagnostics"
                  open={diagnostics}
                >
                  <summary
                    onClick={(event) => {
                      event.preventDefault();
                      setDiagnostics(!diagnostics);
                    }}
                  >
                    同步诊断与原始投影记录
                  </summary>
                  {diagnostics && (
                    <>
                      <LiveSyncStatus lineageId={v.state.lineageId} />
                      <HubLiveView lineageId={v.state.lineageId} />
                    </>
                  )}
                </details>
              </details>
              {tab === "history" && (
                <SessionHistory
                  id={v.id}
                  count={v.state.historyHead.recordCount}
                />
              )}
              {tab === "chat" && (
                <HubChatView
                  key={v.state.lineageId}
                  lineageId={v.state.lineageId}
                  agent={v.agent}
                  run={run}
                  inputLock={activeTerminalRun ? inputLock : undefined}
                  runnerOnline={
                    devices.find(
                      (device) => device.id === run?.runtime.deviceId,
                    )?.online ?? !admin
                  }
                  onSwitchToTerminal={() => setTab("terminal")}
                />
              )}
              {activeTerminalRun && run ? (
                <LiveTerminal
                  key={`${v.id}:${run.id}`}
                  launchId={run.id}
                  remotePath={`/api/hub/executions/${encodeURIComponent(v.id)}/terminal`}
                  hidden={tab !== "terminal"}
                  onInputLockChange={setInputLock}
                />
              ) : (
                tab === "terminal" && (
                  <p className="panel-hint">
                    选择 Runner 启动后可使用终端。查看历史无需来源 Runner 在线。
                  </p>
                )
              )}
              {Object.values(v.state.runs)
                .filter(
                  (r) =>
                    r.worktree &&
                    !r.worktree.bound &&
                    r.worktree.status !== "removed",
                )
                .map((r) => {
                  const w = r.worktree!;
                  const stopped = ["stopped", "failed", "not_started"].includes(
                    r.state,
                  );
                  return (
                    <details key={r.id} className="hub-copies">
                      <summary>
                        {stopped ? "历史隔离工作区" : "运行隔离工作区"} ·{" "}
                        {deviceName(r.runtime.deviceId)}
                      </summary>
                      <p>{w.path}</p>
                      <p>
                        {
                          {
                            restored: "已检出检查点",
                            clean: "内容与检出版本一致",
                            modified: "有本地变化",
                            blocked: "清理已阻止，请先保存修改",
                            cleanup_requested: "等待设备安全清理",
                            discard_requested: "等待设备丢弃目录",
                          }[w.status]
                        }
                      </p>
                      {admin && stopped && (
                        <button
                          disabled={busy}
                          onClick={() =>
                            void act("cleanup_worktree", false, undefined, r.id)
                          }
                        >
                          安全清理
                        </button>
                      )}
                      {admin && stopped && w.status === "blocked" && (
                        <button
                          disabled={busy}
                          onClick={() => {
                            if (
                              window.confirm(
                                "永久丢弃此隔离目录中的全部本地修改和忽略文件？",
                              )
                            )
                              void act(
                                "discard_worktree",
                                false,
                                undefined,
                                r.id,
                              );
                          }}
                        >
                          确认丢弃修改
                        </button>
                      )}
                    </details>
                  );
                })}
              {admin &&
                run?.state === "not_started" &&
                run.failure?.reason === "preparation_failed" &&
                run.restoreCheckpointId && (
                  <button
                    disabled={busy}
                    onClick={() =>
                      void act("retry_restore", false, undefined, run.id)
                    }
                  >
                    重试此工作区恢复
                  </button>
                )}
              <details className="hub-copies">
                <summary>本地副本（{currentCopies.length}）</summary>
                {currentCopies.length === 0 && <p>暂无当前绑定的本地副本。</p>}
                {currentCopies.map((c) => (
                  <p key={c.copyId}>
                    {deviceName(c.deviceId)} · {c.nativeKey}
                  </p>
                ))}
              </details>
              {historicalCopies.length > 0 && (
                <details className="hub-copies">
                  <summary>副本历史（{historicalCopies.length}）</summary>
                  <p>
                    以下记录已不再是 Runner 当前绑定的副本，不计入本地副本数量。
                  </p>
                  {historicalCopies.map((c) => (
                    <p key={c.copyId}>
                      {deviceName(c.deviceId)} · {c.nativeKey}
                    </p>
                  ))}
                </details>
              )}
              {admin && (
                <details className="hub-danger">
                  <summary>删除会话</summary>
                  <p>
                    删除 Hub 保存的会话、已同步历史和检查点。Runner
                    上的原生会话文件不受影响，删除后仍可重新导入。
                  </p>
                  {removeArmed ? (
                    <>
                      <p role="alert">此操作不可撤销。</p>
                      <div className="hub-danger-actions">
                        <button disabled={busy} onClick={() => void remove()}>
                          确认删除
                        </button>
                        <button
                          disabled={busy}
                          onClick={() => setRemoveArmed(false)}
                        >
                          取消
                        </button>
                      </div>
                    </>
                  ) : (
                    <button
                      disabled={busy || live || pending || unknown}
                      onClick={() => setRemoveArmed(true)}
                    >
                      删除会话
                    </button>
                  )}
                  {(live || pending || unknown) && (
                    <p>
                      请先停止运行或取消待启动任务；状态未知的运行需先完成异常恢复。
                    </p>
                  )}
                </details>
              )}
            </>
          ) : (
            <section className="hub-empty">
              <MessageSquare size={32} />
              <h2>{loading ? "正在读取会话" : "选择一个会话"}</h2>
              <p>
                新建会话，或从 Runner 本地会话中选择导入。后续可以选择不同的
                Runner 执行。
              </p>
            </section>
          )}
        </div>
      </main>
      {admin && drawer && <DeviceDrawer onClose={() => setDrawer(false)} />}
      {admin && tokensOpen && (
        <TokenDrawer onClose={() => setTokensOpen(false)} />
      )}
    </div>
  );
}
function SessionHistory({ id, count }: { id: string; count: number }) {
  const [messages, setMessages] = useState<Message[]>([]),
    [error, setError] = useState(""),
    [limit, setLimit] = useState(128);
  const load = useCallback(
    async (current: () => boolean) => {
      try {
        const start = Math.max(0, count - limit);
        const out: Message[] = [];
        for (let after = start; after < count;) {
          const page = await api<{ lines: string[] }>(
            `/hub/protocol/lineages/${encodeURIComponent(id)}/history?after=${after}`,
          );
          if (!current()) return;
          if (!page.lines.length) break;
          for (const line of page.lines) {
            const row = JSON.parse(line) as { messages: Message[] };
            out.push(...row.messages);
          }
          after += page.lines.length;
        }
        if (current()) {
          setMessages(out);
          setError("");
        }
      } catch (e) {
        if (current()) setError(failure(e));
      }
    },
    [id, count, limit],
  );
  useLiveRefresh(load, "history");
  return (
    <section className="hub-history" aria-label="会话历史">
      {error && <p role="alert">{error}</p>}
      {limit < count && (
        <button onClick={() => setLimit((n) => n + 128)}>加载更早历史</button>
      )}
      {messages.map((m, i) => (
        <article key={i}>
          <strong>{m.role}</strong>
          <pre>{m.text}</pre>
        </article>
      ))}
      {!messages.length && <p className="panel-hint">暂无已同步历史。</p>}
    </section>
  );
}
