import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { FolderGit2, MessageSquare, PanelLeft, RefreshCw } from "lucide-react";
import {
  api,
  agentName,
  fetchClientPolicy,
  updateClientPolicy,
  resolveAgentOptions,
  type Agent,
  type DeviceInfo,
} from "./api";
import { sessionCurrent, sessionEpoch } from "./authView";
import { sendHubSessionCommand } from "./hubCommands";
import {
  loadHubStartPrefs,
  saveHubStartPrefs,
} from "./hubStartPrefs";
import { candidateTitle } from "./candidateTitle";
import {
  failure,
  requiresRecoveryConfirmation,
  requiresRuntimeReplacement,
} from "./hubFailure";
import {
  canAutoConfirmRecovery,
  isSameDeviceReplacement,
  previousRunDevice,
} from "./recoveryPolicy";
import HubCandidatesView from "./HubCandidatesView";
import HubSessionDetail from "./HubSessionDetail";
import { RemoteOnlyToggle } from "./HubRunStatusBar";
import HubSidebar from "./HubSidebar";
import { useAgents } from "./launches";
import { useLiveRefresh } from "./liveRefresh";
import DeviceDrawer from "./DeviceDrawer";
import TokenDrawer from "./TokenDrawer";
import { usePendingHubMessages } from "./usePendingHubMessages";
import RecoveryDialog from "./RecoveryDialog";
import ProjectCreateDialog from "./ProjectCreateDialog";
import RuntimeReplacementDialog from "./RuntimeReplacementDialog";
import type { ReplacementRequest } from "./RuntimeReplacement";
import { ProjectWorkspaces, type Catalog } from "./ProjectWorkspaces";
import {
  candidateKey,
  candidateStatus,
  buildSessionGroups,
  forkCountsByParent,
  indexViewsById,
  isSessionActive,
  sessionGroupFolded,
  sessionTitle,
  summarizeProjects,
  type Candidate,
  type ClientPolicyState,
  type SessionFilter,
  type View,
  type WorkspaceChoice,
} from "./hubWorkspaceModel";
import HubProjectsBoard from "./HubProjectsBoard";

export default function HubWorkspace({
  admin,
  onLogout,
}: {
  admin: boolean;
  onLogout: () => void;
}) {
  const [views, setViews] = useState<View[]>([]),
    [devices, setDevices] = useState<DeviceInfo[]>([]),
    [candidates, setCandidates] = useState<Candidate[]>([]),
    [autoListen, setAutoListen] = useState(false);
  const [catalog, setCatalog] = useState<Catalog>({
      projects: {},
      workspaces: {},
    }),
    [projectId, setProjectId] = useState("");
  const [section, setSection] = useState<
      "sessions" | "candidates" | "projects"
    >("sessions"),
    [selected, setSelected] = useState(""),
    [device, setDevice] = useState(""),
    [target, setTarget] = useState(""),
    [workspaceMode, setWorkspaceMode] = useState("default"),
    [createProjectOpen, setCreateProjectOpen] = useState(false),
    [workspacePath, setWorkspacePath] = useState(""),
    [query, setQuery] = useState(""),
    [candidateQuery, setCandidateQuery] = useState(""),
    [candidateFilter, setCandidateFilter] = useState<
      "all" | "listening" | "unimported"
    >("all"),
    [toggleKey, setToggleKey] = useState(""),
    [candidateMenu, setCandidateMenu] = useState(""),
    [rowErrors, setRowErrors] = useState<Record<string, string>>({});
  const [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [loading, setLoading] = useState(true),
    [drawer, setDrawer] = useState(false),
    [tokensOpen, setTokensOpen] = useState(false),
    [creating, setCreating] = useState(false),
    [title, setTitle] = useState(""),
    [agent, setAgent] = useState<Agent>("claude"),
    agents = useAgents(true),
    agentOptions = resolveAgentOptions(agents, ["claude", "codex"]),
    [settingsOpen, setSettingsOpen] = useState(false),
    [recoveryOpen, setRecoveryOpen] = useState(false),
    [replacementOpen, setReplacementOpen] = useState(false),
    [replacement, setReplacement] = useState<ReplacementRequest | null>(null),
    [confirm, setConfirm] = useState(false),
    [sessionFilter, setSessionFilter] = useState<SessionFilter>("all"),
    [collapseOverrides, setCollapseOverrides] = useState<
      Record<string, boolean>
    >({});
  // Guard reloads against unmounts, identity changes and overlapping requests:
  // only the newest response may write state.
  const mountedRef = useRef(true);
  const reloadSeqRef = useRef(0);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);
  const [remoteOnly, setRemoteOnly] = useState(false);
  const [policyState, setPolicyState] = useState<ClientPolicyState>("loading");
  const [policyError, setPolicyError] = useState("");
  const [scanNotice, setScanNotice] = useState("");
  const scanNoticeTimer = useRef<number | undefined>(undefined);
  const [mobileNavCollapsed, setMobileNavCollapsed] = useState(false);
  useEffect(() => {
    setAgent((current) => {
      if (agentOptions.some((item) => item.name === current)) return current;
      return agentOptions.some((item) => item.name === "claude")
        ? "claude"
        : (agentOptions[0]?.name ?? "claude");
    });
  }, [agents]);
  useEffect(
    () => () => {
      if (scanNoticeTimer.current) window.clearTimeout(scanNoticeTimer.current);
    },
    [],
  );
  // Short-lived operator feedback for automatic decisions (same-device
  // recovery/replacement) that would otherwise look like an unexplained start.
  const showNotice = useCallback((text: string, ms = 8000) => {
    setScanNotice(text);
    if (scanNoticeTimer.current) window.clearTimeout(scanNoticeTimer.current);
    scanNoticeTimer.current = window.setTimeout(() => setScanNotice(""), ms);
  }, []);
  const guardedReload = useCallback(
    async (isLiveCurrent?: () => boolean) => {
      // Monotonic request sequence + mount/identity/session guards: a stale
      // response from a previous identity, session or reload may never write.
      const seq = ++reloadSeqRef.current;
      const epoch = sessionEpoch();
      const current = () =>
        mountedRef.current &&
        seq === reloadSeqRef.current &&
        sessionCurrent(epoch) &&
        (!isLiveCurrent || isLiveCurrent());
      try {
        const v = await api<View[]>("/hub/sessions");
        if (!current()) return;
        setViews(v);
        if (admin) {
          const [ds, inv, projects] = await Promise.all([
            api<{ devices: DeviceInfo[] }>("/hub/devices"),
            api<{ candidates: Candidate[]; autoListen?: boolean }>(
              "/hub/candidates",
            ),
            api<Catalog>("/hub/projects"),
          ]);
          if (!current()) return;
          setDevices(ds.devices);
          setCandidates(inv.candidates);
          setAutoListen(Boolean(inv.autoListen));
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
  useLiveRefresh(guardedReload, "directory devices executions history");
  useEffect(() => {
    let cancelled = false;
    const epoch = sessionEpoch();
    void fetchClientPolicy()
      .then((policy) => {
        if (cancelled || !sessionCurrent(epoch)) return;
        setRemoteOnly(policy.remoteOnly);
        setPolicyState("ready");
      })
      .catch((cause) => {
        if (cancelled || !sessionCurrent(epoch)) return;
        setPolicyError(failure(cause));
        setPolicyState("error");
      });
    return () => {
      cancelled = true;
    };
  }, []);
  const toggleRemoteOnly = async () => {
    const previous = remoteOnly;
    const next = !previous;
    // Optimistic switch with rollback: the failure must not leave the UI
    // claiming a policy the Hub never accepted.
    setRemoteOnly(next);
    setPolicyState("saving");
    setPolicyError("");
    try {
      const policy = await updateClientPolicy(next);
      setRemoteOnly(policy.remoteOnly);
      setPolicyState("ready");
    } catch (cause) {
      setRemoteOnly(previous);
      setPolicyError(failure(cause));
      setPolicyState("error");
    }
  };
  // Start problems (offline Runner, missing path) are resolved in the settings
  // modal now; the status row simply opens it.
  const revealStartPanel = useCallback(() => setSettingsOpen(true), []);
  const v = useMemo(
      () => views.find((item) => item.id === selected),
      [views, selected],
    ),
    run = v?.state.runs[v.state.currentRun ?? ""],
    lease = v?.state.lease;
  // After switching sessions the picker is cleared, but "retry start" must still
  // target the Runner that owns the failed run instead of sending an empty id.
  const effectiveTarget = target || run?.runtime.deviceId || "";
  // Every launch setting is remembered per session, so reopening the settings
  // modal starts from the configuration that was used last time.
  const selectTarget = useCallback(
    (value: string) => {
      setTarget(value);
      setWorkspaceMode("default");
      setWorkspacePath("");
      if (selected) {
        saveHubStartPrefs(selected, {
          target: value,
          workspaceMode: "default",
          workspacePath: "",
        });
      }
    },
    [selected],
  );
  const chooseWorkspaceMode = useCallback(
    (mode: string) => {
      setWorkspaceMode(mode);
      if (selected) {
        saveHubStartPrefs(selected, {
          target: effectiveTarget,
          workspaceMode: mode,
          workspacePath,
        });
      }
    },
    [selected, effectiveTarget, workspacePath],
  );
  const updateWorkspacePath = useCallback(
    (path: string) => {
      setWorkspacePath(path);
      if (selected) {
        saveHubStartPrefs(selected, {
          target: effectiveTarget,
          workspaceMode: "manual",
          workspacePath: path,
        });
      }
    },
    [selected, effectiveTarget],
  );
  // If the recovery dialog opens before the device list has loaded (or the
  // opener did not preselect), pick the old device once it is available and
  // pre-acknowledge the same-device risk. Another device stays manual.
  const recoveryAutoPick = useRef(false);
  useEffect(() => {
    if (!recoveryOpen) {
      recoveryAutoPick.current = false;
      return;
    }
    if (recoveryAutoPick.current || target) return;
    const previous = previousRunDevice(v);
    const usable = devices.some(
      (device) =>
        device.id === previous &&
        device.online !== false &&
        device.status !== "revoked",
    );
    if (!usable || !previous) return;
    recoveryAutoPick.current = true;
    setTarget(previous);
    setConfirm(true);
  }, [devices, recoveryOpen, target, v]);
  useEffect(() => {
    // Restore the configuration this session used last time; fall back to the
    // derived defaults (recorded directory / project default) when absent.
    const prefs = loadHubStartPrefs(selected);
    setTarget(prefs?.target ?? "");
    setWorkspaceMode(prefs?.workspaceMode ?? "default");
    setWorkspacePath(prefs?.workspacePath ?? "");
    setSettingsOpen(false);
    setConfirm(false);
    setRecoveryOpen(false);
  }, [selected]);
  // On phones the session list collapses to a compact bar as soon as a session
  // is open; the bar re-opens it. Desktop keeps the persistent two columns.
  useEffect(() => {
    if (window.matchMedia("(max-width: 700px)").matches)
      setMobileNavCollapsed(Boolean(selected));
  }, [selected]);
  // Workspace resolution follows the device the start will actually use. A
  // retry from the status row has no picker target, but still runs on the
  // device that owns the failed run; reading the empty picker here would look
  // like "no recorded directory" and force a new workspace (which then needs
  // a checkpoint that may not exist).
  const savedPath = v?.state.deviceWorkspaces?.[effectiveTarget];
  const nativePath = candidates.find(
    (c) =>
      c.deviceId === effectiveTarget && c.lineageId === selected && c.present,
  )?.cwd;
  const project = catalog.projects[v?.state.projectId ?? ""];
  const projectDefault =
    catalog.workspaces[project?.defaults[effectiveTarget] ?? ""];
  const boundWorkspace =
    catalog.workspaces[v?.state.workspaceBindings?.[effectiveTarget] ?? ""];
  const runWorkspacePath =
    run && run.runtime?.deviceId === effectiveTarget
      ? run.workspacePath
      : undefined;
  const recordedPath =
    boundWorkspace?.path || savedPath || runWorkspacePath || nativePath;
  const knownPath = recordedPath || projectDefault?.path;
  const manualWorkspace = workspaceMode === "manual";
  const workspaceValue =
    workspaceMode === "default" && !recordedPath
      ? projectDefault
        ? "project-default"
        : "manual"
      : workspaceMode;
  const workspaceChoices: WorkspaceChoice[] = [];
  const seenPaths = new Set<string>();
  const addPathChoice = (choice: WorkspaceChoice) => {
    const key = (choice.path ?? "").replace(/[\\/]+/g, "\\").toLowerCase();
    if (key && seenPaths.has(key)) return;
    if (key) seenPaths.add(key);
    workspaceChoices.push(choice);
  };
  if (effectiveTarget) {
    if (recordedPath)
      addPathChoice({
        value: "default",
        label: "原会话目录",
        detail: recordedPath,
        group: "continue",
        recommended: true,
        path: recordedPath,
      });
    if (project && projectDefault)
      addPathChoice({
        value: "project-default",
        label: "项目默认目录",
        detail: projectDefault.path,
        group: "continue",
        path: projectDefault.path,
      });
    if (project) {
      for (const w of Object.values(catalog.workspaces)) {
        if (w.projectId === project.id && w.deviceId === effectiveTarget)
          addPathChoice({
            value: `workspace:${w.id}`,
            label: "已有工作区",
            detail: w.path,
            group: "other",
            path: w.path,
          });
      }
    }
    workspaceChoices.push({
      value: "manual",
      label: "指定本地仓库",
      detail: "填写该 Runner 上已有仓库的绝对路径",
      group: "other",
    });
  }
  useEffect(() => {
    if (workspaceMode === "default" && !recordedPath) {
      setWorkspaceMode(projectDefault ? "project-default" : "manual");
    }
  }, [workspaceMode, recordedPath, projectDefault]);
  // Every start names its workspace. Manual mode needs text; a recorded or
  // project-default directory is explicit once selected.
  const explicitWorkspace =
    workspaceMode === "manual"
      ? workspacePath.trim()
      : workspaceMode === "project-default"
        ? (projectDefault?.path ?? "")
        : workspaceMode.startsWith("workspace:")
          ? workspaceMode.slice(10)
          : workspaceMode === "default"
            ? recordedPath
            : "";
  const missingPath = !explicitWorkspace;
  const createID = useRef(`hub-${crypto.randomUUID()}`);
  // A fenced start may carry a pending runtime replacement. Same-device
  // replacements are confirmed automatically; a cross-device pair (or a
  // background discovery) still requires the manual review card.
  const resolveReplacement = useCallback(
    async (autoConfirm: boolean): Promise<"auto" | "manual" | "none"> => {
      try {
        const snapshot = await api<{ replacements?: ReplacementRequest[] }>(
          "/hub/protocol/snapshot",
          "GET",
        );
        const pending = (snapshot.replacements ?? []).find(
          (item) => !item.usedAt,
        );
        if (!pending) return "none";
        if (autoConfirm && isSameDeviceReplacement(pending)) {
          await api("/hub/protocol/actions", "POST", {
            version: 1,
            action: "runtime.replacement.confirm",
            requestId: `replacement-${pending.id}`,
            replacement: {
              id: pending.id,
              oldRuntime: pending.oldRuntime,
              newRuntime: pending.newRuntime,
            },
          });
          return "auto";
        }
        setReplacement(pending);
        setReplacementOpen(true);
        return "manual";
      } catch {
        return "none";
      }
    },
    [],
  );
  const act = async (
    action: string,
    recovery = false,
    checkpointId?: string,
    runId?: string,
    extra: Record<string, unknown> = {},
    autoConfirm = true,
  ): Promise<boolean> => {
    if (!v) return false;
    setBusy(true);
    setError("");
    try {
      // A retry from the session status row may have no explicit picker target;
      // fall back to the Runner that owns the failed run rather than an empty id.
      const actionTarget = action === "start" ? effectiveTarget : target;
      const result = await sendHubSessionCommand(v.id, {
        action,
        deviceId: actionTarget,
        requestId:
          action === "fork"
            ? `hub-${crypto.randomUUID()}`
            : crypto.randomUUID(),
        recoveryConfirmed: recovery,
        ...(action === "start" && !extra.sourceRunId
          ? workspaceMode === "manual" && workspacePath.trim()
            ? { workspacePath: workspacePath.trim(), workspaceMode: "existing" }
            : workspaceMode === "project-default" && projectDefault
              ? { workspacePath: projectDefault.path, workspaceMode: "existing" }
              : workspaceMode.startsWith("workspace:")
                ? { workspaceId: workspaceMode.slice(10), workspaceMode: "existing" }
                : workspaceMode === "default" && boundWorkspace
                  ? { workspaceId: boundWorkspace.id, workspaceMode: "existing" }
                  : workspaceMode === "default" && recordedPath
                    ? { workspacePath: recordedPath, workspaceMode: "existing" }
                    : {}
          : {}),
        checkpointId,
        runId,
        ...extra,
      });
      if (action === "start") {
        saveHubStartPrefs(v.id, {
          target: actionTarget,
          workspaceMode,
          workspacePath,
        });
      }
      if ((action === "fork" || action === "branch_promote") && result.id)
        setSelected(result.id);
      await guardedReload();
      return true;
    } catch (e) {
      // A non-managed directory needs an explicit upload approval before the
      // checkpoint can include its files. Ask, record the consent, and retry.
      if (
        action === "checkpoint" &&
        String(e).includes("snapshot_consent_required")
      ) {
        const consentTarget = target || effectiveTarget;
        const workspacePath =
          v?.state.deviceWorkspaces?.[consentTarget] ?? "";
        if (
          workspacePath &&
          window.confirm(
            `“${workspacePath}”不是 AgentRepo 托管工作区。是否允许把目录内容（按排除规则）上传到 Hub 作为目录快照？`,
          )
        ) {
          try {
            await sendHubSessionCommand(v!.id, {
              action: "snapshot_consent",
              deviceId: consentTarget,
              workspacePath,
              requestId: crypto.randomUUID(),
            });
            return await act("checkpoint", recovery, checkpointId, runId, extra);
          } catch (consentError) {
            setError(failure(consentError));
            return false;
          }
        }
        setError("已取消目录快照授权，未上传任何文件。");
        return false;
      }
      const message = failure(e);
      setError(message);
      // Older stop_unknown runs still require confirmation when the start
      // moves to another device. On the device that owns the old runtime the
      // operator is already acting there, so the recovery is confirmed once
      // automatically and the notice records it.
      if (requiresRecoveryConfirmation(e)) {
        const actionTarget = action === "start" ? effectiveTarget : target;
        if (
          autoConfirm &&
          action === "start" &&
          canAutoConfirmRecovery(v, actionTarget)
        ) {
          showNotice(
            "已在同一设备自动确认异常恢复并继续启动；跨设备启动仍需人工确认。",
          );
          return await act(action, true, checkpointId, runId, extra, false);
        }
        setConfirm(false);
        setRecoveryOpen(true);
      } else if (requiresRuntimeReplacement(e)) {
        // The fenced response is also used when a pending runtime replacement
        // is waiting; auto-confirm the same-device pair, otherwise show the
        // exact request instead of asking for a generic refresh.
        const resolved = await resolveReplacement(
          autoConfirm && action === "start",
        );
        if (resolved === "auto") {
          showNotice("已自动确认同一设备的运行实例替换并继续启动。");
          return await act(action, recovery, checkpointId, runId, extra, false);
        }
      }
      return false;
    } finally {
      setBusy(false);
    }
  };
  const originalWorkspace = (view: View) => {
    const run = view.state.runs[view.state.currentRun ?? ""];
    const device =
      view.state.lease?.runtime.deviceId ||
      run?.runtime.deviceId ||
      Object.keys(view.state.deviceWorkspaces ?? {})[0] ||
      view.workspace?.deviceId ||
      "";
    const workspaceId = view.state.workspaceBindings?.[device] ?? "";
    const path =
      view.state.deviceWorkspaces?.[device] ||
      (workspaceId ? catalog.workspaces[workspaceId]?.path : "") ||
      view.workspace?.cwd ||
      candidates.find(
        (candidate) =>
          candidate.lineageId === view.id &&
          (!device || candidate.deviceId === device) &&
          candidate.present,
      )?.cwd ||
      "";
    return { device, workspaceId, path };
  };
  const startInPlace = async (view: View) => {
    const { device, workspaceId, path } = originalWorkspace(view);
    if (!device || (!workspaceId && !path)) {
      setSelected(view.id);
      setError("没有记录可用的原工作区，请在会话操作中选择启动位置。");
      return;
    }
    setBusy(true);
    setError("");
    try {
      await sendHubSessionCommand(view.id, {
        action: "start",
        deviceId: device,
        requestId: crypto.randomUUID(),
        recoveryConfirmed: false,
        ...(workspaceId
          ? { workspaceId, workspaceMode: "existing" }
          : { workspacePath: path }),
      });
      setSelected(view.id);
      await guardedReload();
    } catch (e) {
      setError(failure(e));
    } finally {
      setBusy(false);
    }
  };
  const stopFromCard = async (view: View) => {
    const { device } = originalWorkspace(view);
    setBusy(true);
    setError("");
    try {
      await sendHubSessionCommand(view.id, {
        action: "stop",
        deviceId: device,
        requestId: crypto.randomUUID(),
      });
      await guardedReload();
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
      await guardedReload();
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
      setSection("sessions");
      setCreating(false);
      setTitle("");
      createID.current = `hub-${crypto.randomUUID()}`;
      await guardedReload();
    } catch (e) {
      setError(failure(e));
    } finally {
      setBusy(false);
    }
  };
  const toggle = async (c: Candidate) => {
    const key = candidateKey(c);
    setCandidateMenu("");
    setToggleKey(key);
    setRowErrors((current) => {
      const next = { ...current };
      delete next[key];
      return next;
    });
    try {
      await api("/hub/listening", "POST", {
        deviceId: c.deviceId,
        id: c.id,
        selected: autoListen ? !c.selected : true,
      });
      await guardedReload();
    } catch (e) {
      // Keep the failure with the row that caused it; other candidates stay
      // usable while the operator reads the reason.
      setRowErrors((current) => ({ ...current, [key]: failure(e) }));
    } finally {
      setToggleKey("");
    }
  };
  const syncCandidate = async (c: Candidate) => {
    if (!c.lineageId) return;
    const key = candidateKey(c);
    setCandidateMenu("");
    setToggleKey(key);
    setRowErrors((current) => {
      const next = { ...current };
      delete next[key];
      return next;
    });
    try {
      await sendHubSessionCommand(c.lineageId, {
        action: "sync",
        deviceId: c.deviceId,
        requestId: `sync-${crypto.randomUUID()}`,
      });
      await guardedReload();
    } catch (e) {
      setRowErrors((current) => ({ ...current, [key]: failure(e) }));
    } finally {
      setToggleKey("");
    }
  };
  const openCandidate = (c: Candidate) => {
    if (!c.lineageId) return;
    setCandidateMenu("");
    setSection("sessions");
    setSelected(c.lineageId);
    setProjectId("");
    setCreating(false);
  };
  // Admin dialogs can jump straight to a session affected by a replacement.
  const openSessionFromAdmin = useCallback((id: string) => {
    setDrawer(false);
    setTokensOpen(false);
    setReplacementOpen(false);
    setReplacement(null);
    setSection("sessions");
    setSelected(id);
    setProjectId("");
    setCreating(false);
  }, []);
  const refresh = async () => {
    setBusy(true);
    setScanNotice("");
    if (scanNoticeTimer.current) window.clearTimeout(scanNoticeTimer.current);
    try {
      if (admin) {
        await api("/hub/scan", "POST", {
          deviceId: section === "candidates" ? device : "",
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
      await guardedReload();
    } catch (e) {
      setError(failure(e));
    } finally {
      setBusy(false);
    }
  };
  const currentRunView = v?.state.runs[v?.state.currentRun ?? ""];
  // A historical stop_unknown run remains in state after a confirmed recovery.
  // It must not keep warning while the current run is already active.
  const unknown = currentRunView?.state === "stop_unknown";
  const live =
    run &&
    ["running", "starting", "initializing", "stopping"].includes(run.state);
  const pending = run?.state === "pending";
  const { pending: pendingMessages, update: updatePendingMessages } =
    usePendingHubMessages(v?.id ?? "", !!live || !!pending);
  const devicesById = useMemo(
    () => new Map(devices.map((item) => [item.id, item])),
    [devices],
  );
  const deviceName = useCallback(
    (id?: string) => devicesById.get(id ?? "")?.name || id || "未选择",
    [devicesById],
  );
  const candidateText = candidateQuery.trim().toLowerCase();
  // Device filter and status filter are independent: counts always describe the
  // selected Runner, so the tabs never promise rows the list cannot show.
  const scopedCandidates = useMemo(
    () => candidates.filter((c) => !device || c.deviceId === device),
    [candidates, device],
  );
  const candidateCounts = useMemo(() => {
    let listening = 0;
    for (const c of scopedCandidates)
      if (candidateStatus(c, autoListen) === "listening") listening++;
    return {
      all: scopedCandidates.length,
      listening,
      unimported: scopedCandidates.length - listening,
    };
  }, [scopedCandidates, autoListen]);
  const filteredCandidates = useMemo(() => {
    const needle = candidateQuery.trim().toLowerCase();
    return scopedCandidates.filter((c) => {
      const status = candidateStatus(c, autoListen);
      if (candidateFilter === "listening" && status !== "listening")
        return false;
      if (candidateFilter === "unimported" && status === "listening")
        return false;
      if (!needle) return true;
      return `${c.title} ${candidateTitle(c.title, c.nativeKey)} ${c.nativeKey} ${c.cwd} ${c.id} ${deviceName(c.deviceId)} ${agentName(c.agent)}`
        .toLowerCase()
        .includes(needle);
    });
  }, [scopedCandidates, candidateFilter, candidateQuery, deviceName, autoListen]);
  // Resolve names before search so a fork-only result keeps its project name.
  // Hub-created sessions share one `Hub 新建会话` group instead of one group per
  // private `local:hub:<id>` project, and a crowded list folds inactive history.
  const sessionGroups = useMemo(
    () =>
      buildSessionGroups(
        views,
        catalog.projects,
        catalog.workspaces,
        query,
        sessionFilter,
        deviceName,
      ),
    [views, catalog.projects, catalog.workspaces, query, sessionFilter, deviceName],
  );
  const activeSessionCount = useMemo(
    () => views.filter(isSessionActive).length,
    [views],
  );
  const foldedGroups = useMemo(() => {
    const folded = new Set<string>();
    const options = {
      totalSessions: views.length,
      query,
      filter: sessionFilter,
      selected,
      overrides: collapseOverrides,
    };
    for (const group of sessionGroups)
      if (sessionGroupFolded(group, options)) folded.add(group.key);
    return folded;
  }, [
    sessionGroups,
    views.length,
    query,
    sessionFilter,
    selected,
    collapseOverrides,
  ]);
  const setGroupFolded = useCallback((key: string, folded: boolean) => {
    setCollapseOverrides((previous) => ({ ...previous, [key]: folded }));
  }, []);
  const setAllGroupsFolded = useCallback(
    (folded: boolean) => {
      setCollapseOverrides(
        Object.fromEntries(sessionGroups.map((group) => [group.key, folded])),
      );
    },
    [sessionGroups],
  );
  // Navigating to a session (from the local list, a project or a reload) must
  // never leave its group folded out of sight.
  useEffect(() => {
    if (!selected) return;
    setCollapseOverrides((previous) => {
      const group = sessionGroups.find((item) =>
        item.items.some((v) => v.id === selected),
      );
      if (!group || previous[group.key] !== true) return previous;
      const next = { ...previous };
      delete next[group.key];
      return next;
    });
  }, [selected, sessionGroups]);
  // Prebuilt lookup tables consumed by the sidebar and the session detail, so a
  // render never re-scans all sessions per row.
  const viewsById = useMemo(() => indexViewsById(views), [views]);
  const forkCountByParent = useMemo(() => forkCountsByParent(views), [views]);
  const onlineDevices = devices.filter((item) => item.online).length;
  const pendingCandidates = candidates.filter((item) => !item.selected).length;
  const projectIds = useMemo(
    () => new Set(Object.keys(catalog.projects)),
    [catalog.projects],
  );
  const projectSummaries = useMemo(
    () => summarizeProjects(catalog, views, devices),
    [catalog, views, devices],
  );
  return (
    <div className={`hub-app${mobileNavCollapsed ? " hub-nav-collapsed" : ""}`}>
      <header className="hub-topbar">
        <div className="brand">
          <FolderGit2 size={18} aria-hidden />
          <strong>AgentRepo</strong>
        </div>
        <span className="mode-pill">
          Hub <strong>{onlineDevices} 在线</strong>
        </span>
        <div className="topbar-actions">
          <RemoteOnlyToggle
            remoteOnly={remoteOnly}
            state={policyState}
            error={policyError}
            onToggle={() => void toggleRemoteOnly()}
            testId="hub-remote-only-toggle"
          />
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
        </div>
      </header>
      {mobileNavCollapsed && (
        <button
          type="button"
          className="hub-mobile-nav-trigger"
          data-testid="hub-mobile-nav-toggle"
          aria-expanded={false}
          aria-label="展开会话与导航"
          onClick={() => setMobileNavCollapsed(false)}
        >
          <PanelLeft size={15} aria-hidden />
          <span className="hub-mobile-nav-title">
            {v ? sessionTitle(v) : "会话与导航"}
          </span>
          <span className="hub-mobile-nav-hint">展开</span>
        </button>
      )}
      <HubSidebar
        sessionGroups={sessionGroups}
        foldedGroups={foldedGroups}
        viewsById={viewsById}
        forkCountByParent={forkCountByParent}
        projectIds={projectIds}
        projectCount={projectSummaries.effective.length}
        sessionCount={views.length}
        activeSessionCount={activeSessionCount}
        onlineDevices={onlineDevices}
        pendingCandidates={pendingCandidates}
        devices={devices}
        section={section}
        selected={selected}
        admin={admin}
        busy={busy}
        query={query}
        sessionFilter={sessionFilter}
        setSessionFilter={setSessionFilter}
        setQuery={setQuery}
        setGroupFolded={setGroupFolded}
        setAllGroupsFolded={setAllGroupsFolded}
        setSelected={setSelected}
        onStartInPlace={(view) => void startInPlace(view)}
        onStop={(view) => void stopFromCard(view)}
        setSection={setSection}
        setProjectId={setProjectId}
        setCreating={setCreating}
        setDrawer={setDrawer}
        setTokensOpen={setTokensOpen}
        setMobileNavCollapsed={setMobileNavCollapsed}
        deviceName={deviceName}
      />
      <main className="hub-main">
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
          {section === "candidates" ? (
            <HubCandidatesView
              candidates={candidates}
              devices={devices}
              autoListen={autoListen}
              candidateFilter={candidateFilter}
              setCandidateFilter={setCandidateFilter}
              candidateQuery={candidateQuery}
              setCandidateQuery={setCandidateQuery}
              candidateCounts={candidateCounts}
              filteredCandidates={filteredCandidates}
              candidateText={candidateText}
              device={device}
              setDevice={setDevice}
              toggleKey={toggleKey}
              candidateMenu={candidateMenu}
              setCandidateMenu={setCandidateMenu}
              rowErrors={rowErrors}
              toggle={(candidate) => void toggle(candidate)}
              syncCandidate={(candidate) => void syncCandidate(candidate)}
              openCandidate={openCandidate}
              deviceName={deviceName}
            />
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
                  {agentOptions.map((item) => (
                    <option key={item.name} value={item.name}>
                      {item.display}
                    </option>
                  ))}
                </select>
              </label>
              <button className="primary" disabled={busy}>
                创建会话
              </button>
              <button type="button" onClick={() => setCreating(false)}>
                取消
              </button>
            </form>
          ) : section === "projects" &&
            projectId &&
            catalog.projects[projectId] ? (
            <ProjectWorkspaces
              key={projectId}
              project={catalog.projects[projectId]}
              catalog={catalog}
              devices={devices}
              sessions={views.filter((s) => s.state.projectId === projectId)}
              agents={agents}
              admin={admin}
              onSession={(id) => {
                setSection("sessions");
                setSelected(id);
                setProjectId("");
              }}
              onBack={() => {
                setSection("projects");
                setProjectId("");
              }}
              onChanged={() => guardedReload()}
              onDeleted={() => {
                setSection("projects");
                setProjectId("");
                void guardedReload();
              }}
            />
          ) : section === "projects" ? (
            <HubProjectsBoard
              summaries={projectSummaries}
              onOpen={(id) => {
                setSection("projects");
                setProjectId(id);
                setSelected("");
                setCreating(false);
              }}
              onCreate={() => setCreateProjectOpen(true)}
            />
          ) : v ? (
            <HubSessionDetail
              key={v.id}
              v={v}
              viewsById={viewsById}
              admin={admin}
              devices={devices}
              candidates={candidates}
              catalog={catalog}
              agents={agents}
              run={run}
              lease={lease}
              live={!!live}
              pending={!!pending}
              unknown={unknown}
              busy={busy}
              target={target}
              workspaceValue={workspaceValue}
              workspaceChoices={workspaceChoices}
              workspacePath={workspacePath}
              manualWorkspace={manualWorkspace}
              missingPath={missingPath}
              effectiveTarget={effectiveTarget}
              deviceName={deviceName}
              remoteOnly={remoteOnly}
              policyState={policyState}
              policyError={policyError}
              toggleRemoteOnly={() => void toggleRemoteOnly()}
              revealStartPanel={revealStartPanel}
              remove={remove}
              act={act}
              setSelected={setSelected}
              setCreating={setCreating}
              setError={setError}
              setRecoveryOpen={setRecoveryOpen}
              setConfirm={setConfirm}
              setTarget={selectTarget}
              setWorkspaceMode={chooseWorkspaceMode}
              setWorkspacePath={updateWorkspacePath}
              settingsOpen={settingsOpen}
              onOpenSettings={() => setSettingsOpen(true)}
              onCloseSettings={() => setSettingsOpen(false)}
              pendingMessages={pendingMessages}
              updatePendingMessages={updatePendingMessages}
            />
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
      {recoveryOpen && v && (
        <RecoveryDialog
          open
          devices={devices}
          target={target}
          onTarget={selectTarget}
          workspacePath={
            run?.worktree?.path ?? v.state.deviceWorkspaces?.[target] ?? ""
          }
          confirm={confirm}
          onConfirmChange={setConfirm}
          busy={busy}
          error={error}
          onCancel={() => {
            if (!busy) {
              setRecoveryOpen(false);
              setConfirm(false);
            }
          }}
          onConfirm={() => {
            void act("start", true).then((ok) => {
              if (ok) {
                setRecoveryOpen(false);
                setConfirm(false);
              }
            });
          }}
        />
      )}
      {createProjectOpen && (
        <ProjectCreateDialog
          devices={devices}
          onClose={() => setCreateProjectOpen(false)}
          onCreated={async (id) => {
            setCreateProjectOpen(false);
            await guardedReload();
            setSection("projects");
            setProjectId(id);
            setSelected("");
            setCreating(false);
          }}
        />
      )}
      <RuntimeReplacementDialog
        open={replacementOpen}
        request={replacement}
        onClose={() => {
          setReplacementOpen(false);
          setReplacement(null);
        }}
        onOpenSession={openSessionFromAdmin}
        onConfirmed={async () => {
          await guardedReload();
          setReplacement(null);
        }}
      />
      {admin && drawer && (
        <DeviceDrawer
          onClose={() => setDrawer(false)}
          onOpenSession={openSessionFromAdmin}
        />
      )}
      {admin && tokensOpen && (
        <TokenDrawer onClose={() => setTokensOpen(false)} />
      )}
    </div>
  );
}
