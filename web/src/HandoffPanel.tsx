import {
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type FormEvent,
} from "react";
import type { Workspace } from "./ProjectWorkspaces";
import {
  ApiError,
  agentName,
  cancelHandoff,
  confirmHandoff,
  createHandoff,
  fetchHandoff,
  fetchHandoffSummary,
  listHandoffs,
  regenerateHandoff,
  retryHandoff,
  type Agent,
  type DeviceInfo,
  type Handoff,
  type HandoffStatus,
  type HandoffSummary,
} from "./api";

/** A native session location that can suggest an absolute target cwd. */
type CwdCandidate = { deviceId: string; cwd: string; present: boolean };

/**
 * Target Agent options for one source. A handoff must change Agent, so a known
 * source only offers the other side; an unknown source offers both and lets the
 * Hub reject a same-Agent request.
 */
export function targetAgentOptions(sourceAgent?: string): Agent[] {
  const source = (sourceAgent ?? "").toLowerCase();
  if (source === "claude") return ["codex"];
  if (source === "codex") return ["claude"];
  return ["codex", "claude"];
}

type Props = {
  admin: boolean;
  sessionId: string;
  /** Source session Agent; narrows the target Agent choices. */
  sourceAgent?: string;
  /** Project the source session belongs to, used to narrow target workspaces. */
  projectId?: string;
  devices: DeviceInfo[];
  candidates: CwdCandidate[];
  /** Project workspaces reported by Runners; the target cwd picker uses these. */
  workspaces: Record<string, Workspace>;
  /** Project default workspace per device, used to preselect the target. */
  workspaceDefaults?: Record<string, string>;
  /** Opens another Hub session, used to jump to the handoff target. */
  onOpenSession?: (id: string) => void;
};

const statusLabels: Record<HandoffStatus, string> = {
  requested: "已请求，等待预检",
  preflighting: "预检中",
  stopping: "正在停止源会话",
  summarizing: "正在生成摘要",
  summary_ready: "等待管理员确认摘要",
  target_creating: "正在创建目标会话",
  ready: "交接完成",
  failed: "交接失败",
  cancelled: "已取消",
};

const failureLabels: Record<string, string> = {
  preflight_failed: "预检未通过",
  stop_failed: "停止源会话失败",
  summarize_timeout: "摘要运行超时",
  summarize_invalid: "摘要结构不合规",
  target_unavailable: "目标设备或 Agent 不可用",
  target_create_failed: "目标会话创建失败",
  target_bind_failed: "目标会话绑定失败",
};

const preflightLabel = (value?: "passed" | "failed"): string => {
  if (value === "passed") return "已通过";
  if (value === "failed") return "未通过";
  return "等待中";
};

const describe = (cause: unknown): string =>
  cause instanceof Error ? cause.message : String(cause);

/**
 * Administrator entry and progress view for a cross-agent handoff: request,
 * preflight, summary preview, confirmation, target progress and the ready
 * target link.
 */
export default function HandoffPanel({
  admin,
  sessionId,
  sourceAgent,
  projectId = "",
  devices,
  candidates,
  workspaces,
  workspaceDefaults,
  onOpenSession,
}: Props) {
  const [current, setCurrent] = useState<Handoff | null>(null);
  const [summary, setSummary] = useState<HandoffSummary | null>(null);
  const [formOpen, setFormOpen] = useState(false);
  const [deviceId, setDeviceId] = useState("");
  const [cwd, setCwd] = useState("");
  const [cwdMode, setCwdMode] = useState<"workspace" | "custom">("custom");
  const [workspaceId, setWorkspaceId] = useState("");
  const targetOptions = useMemo(() => targetAgentOptions(sourceAgent), [sourceAgent]);
  const [agent, setAgent] = useState<Agent>(() => targetAgentOptions(sourceAgent)[0]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [workspaceNotice, setWorkspaceNotice] = useState("");
  const requestRef = useRef<string | null>(null);
  const epochRef = useRef(0);
  const sessionRef = useRef(sessionId);
  const workspaceTouch = useRef(false);
  const deviceInit = useRef(deviceId);
  sessionRef.current = sessionId;
  const sameSession = (epoch: number, source: string) =>
    epochRef.current === epoch && sessionRef.current === source;
  const remember = (epoch: number, source: string, next: Handoff) => {
    if (!sameSession(epoch, source) || next.sourceLineageId !== source) return;
    setCurrent(next);
  };
  const cwdListId = useId();

  useEffect(() => {
    const epoch = ++epochRef.current;
    const source = sessionId;
    let cancelled = false;
    setCurrent(null);
    setSummary(null);
    setFormOpen(false);
    setDeviceId("");
    setCwd("");
    setCwdMode("custom");
    setWorkspaceId("");
    setWorkspaceNotice("");
    setError("");
    requestRef.current = null;
    listHandoffs(source)
      .then((records) => {
        if (cancelled || !sameSession(epoch, source)) return;
        const next =
          records.find((item) => item.active) ?? records[0] ?? null;
        if (next && next.sourceLineageId !== source) return;
        setCurrent(next);
      })
      .catch((cause) => {
        if (!cancelled && sameSession(epoch, source)) setError(describe(cause));
      });
    return () => {
      cancelled = true;
    };
  }, [sessionId]);

  const status = current?.status;
  const polling = !!current?.active;

  useEffect(() => {
    if (!current || !current.active) return;
    const id = current.id;
    const epoch = epochRef.current;
    const source = sessionRef.current;
    let cancelled = false;
    // One request at a time, and no background polling while the tab is hidden.
    let running = false;
    const poll = () => {
      if (cancelled || running || document.hidden) return;
      running = true;
      fetchHandoff(id)
        .then((next) => {
          if (!cancelled) remember(epoch, source, next);
        })
        .catch((cause) => {
          if (!cancelled && sameSession(epoch, source)) setError(describe(cause));
        })
        .finally(() => {
          running = false;
        });
    };
    const onVisible = () => {
      if (!document.hidden) poll();
    };
    const timer = window.setInterval(poll, 2000);
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [current?.id, current?.status]);

  useEffect(() => {
    if (!current || current.status !== "summary_ready") {
      setSummary(null);
      return;
    }
    const id = current.id;
    const epoch = epochRef.current;
    const source = sessionRef.current;
    let cancelled = false;
    fetchHandoffSummary(id)
      .then((next) => {
        if (!cancelled && sameSession(epoch, source)) setSummary(next);
      })
      .catch((cause) => {
        if (!cancelled && sameSession(epoch, source)) setError(describe(cause));
      });
    return () => {
      cancelled = true;
    };
  }, [current?.id, current?.status]);

  useEffect(() => {
    // Keep the selection valid when the source session (and its Agent) changes.
    setAgent((current) =>
      targetOptions.includes(current) ? current : targetOptions[0],
    );
  }, [targetOptions]);

  const workspaceOptions = useMemo(
    () =>
      Object.values(workspaces).filter(
        (workspace) =>
          workspace.deviceId === deviceId &&
          (!projectId || workspace.projectId === projectId),
      ),
    [workspaces, deviceId, projectId],
  );

  useEffect(() => {
    const mark = `${sessionId}:${deviceId}`;
    const changed = deviceInit.current !== mark;
    if (changed) {
      deviceInit.current = mark;
      workspaceTouch.current = false;
      setWorkspaceNotice("");
      setCwd("");
      setWorkspaceId("");
      setCwdMode(deviceId ? "workspace" : "custom");
    }
    if (!deviceId) return;
    // A catalog refresh validates the current choice. A new default is applied
    // only when the device or source session changed, or when that change had
    // no workspace to select yet.
    const settled = !changed && (workspaceTouch.current || workspaceId !== "");
    if (settled) {
      if (cwdMode === "workspace" && workspaceId) {
        const still = workspaceOptions.find((item) => item.id === workspaceId);
        if (!still) {
          workspaceTouch.current = true;
          setWorkspaceId("");
          setCwd("");
          setCwdMode("custom");
          setWorkspaceNotice("所选工作区已不在当前目录中，请重新选择。");
        } else if (still.path !== cwd) {
          setCwd(still.path);
        }
      }
      return;
    }
    const preferred =
      workspaceOptions.find(
        (workspace) => workspace.id === workspaceDefaults?.[deviceId],
      ) ?? workspaceOptions[0];
    if (!preferred) return;
    setCwdMode("workspace");
    setWorkspaceId(preferred.id);
    setCwd(preferred.path);
  }, [sessionId, deviceId, workspaceOptions, workspaceDefaults, cwdMode, workspaceId, cwd]);

  if (!admin) return null;

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (busy) return;
    if (!deviceId) {
      setError("请选择目标设备。");
      return;
    }
    if (!cwd.trim()) {
      setError("请填写目标设备上的绝对工作目录。");
      return;
    }
    const epoch = epochRef.current;
    const source = sessionId;
    setBusy(true);
    setError("");
    // Reuse one idempotency key until the request succeeds, so a retry after a
    // lost response resolves to the same record.
    requestRef.current ??= `handoff-${crypto.randomUUID()}`;
    try {
      const created = await createHandoff({
        sourceLineageId: source,
        targetDeviceId: deviceId,
        targetCwd: cwd.trim(),
        targetAgent: agent,
        requestId: requestRef.current,
      });
      if (!sameSession(epoch, source) || created.sourceLineageId !== source) return;
      setCurrent(created);
      setFormOpen(false);
      requestRef.current = null;
    } catch (cause) {
      if (sameSession(epoch, source)) setError(describe(cause));
    } finally {
      if (sameSession(epoch, source)) setBusy(false);
    }
  };

  const settle = async (
    id: string,
    run: () => Promise<Handoff>,
    onApplied?: () => void,
  ) => {
    const epoch = epochRef.current;
    const source = sessionRef.current;
    setBusy(true);
    setError("");
    try {
      const next = await run();
      if (!sameSession(epoch, source)) return;
      remember(epoch, source, next);
      onApplied?.();
    } catch (cause) {
      if (!sameSession(epoch, source)) return;
      setError(describe(cause));
      if (cause instanceof ApiError && cause.status === 409) {
        try {
          const latest = await fetchHandoff(id);
          if (sameSession(epoch, source)) remember(epoch, source, latest);
        } catch {
          /* keep the conflict message */
        }
      }
    } finally {
      if (sameSession(epoch, source)) setBusy(false);
    }
  };

  const cancel = async () => {
    if (!current || busy) return;
    const id = current.id;
    await settle(id, () => cancelHandoff(id));
  };

  const confirm = async () => {
    if (!current || busy) return;
    const id = current.id;
    await settle(id, () => confirmHandoff(id));
  };

  const retry = async () => {
    if (!current || busy) return;
    const id = current.id;
    await settle(id, () => retryHandoff(id));
  };

  const regenerate = async () => {
    if (!current || busy) return;
    const id = current.id;
    await settle(id, () => regenerateHandoff(id), () => setSummary(null));
  };

  const deviceName = (id: string) =>
    devices.find((device) => device.id === id)?.name || id;
  const skillVersion = summary?.summary.skillVersion
    ? summary.summary.skillVersion.slice(0, 12)
    : "";
  const tokens =
    summary?.summary.tokensEstimated ?? current?.summaryTokensEstimated ?? 0;
  const bytes = summary?.summary.bytes ?? current?.summaryBytes ?? 0;
  const redactions =
    summary?.summary.redactionCount ?? current?.redactionCount ?? 0;
  const suggestions = candidates
    .filter(
      (candidate) =>
        candidate.deviceId === deviceId && candidate.present && candidate.cwd,
    )
    .map((candidate) => candidate.cwd);

  return (
    <section
      className="session-handoff"
      aria-label="跨 Agent 交接"
      data-testid="handoff-panel"
    >
      <div className="session-handoff-head">
        <strong>跨 Agent 交接</strong>
        {status && (
          <span className={`handoff-status ${status}`} data-testid="handoff-status">
            {statusLabels[status]}
          </span>
        )}
        {status === "ready" && (
          <span className="handoff-source-badge" data-testid="handoff-source-badge">
            已交接
          </span>
        )}
        <button
          type="button"
          className="primary"
          data-testid="handoff-open-form"
          disabled={busy || polling}
          onClick={() => setFormOpen((open) => !open)}
        >
          交接给其他 Agent
        </button>
      </div>

      {current && (
        <div className="session-handoff-progress" data-testid="handoff-progress">
          <dl>
            <div>
              <dt>源会话</dt>
              <dd>
                <code>{current.sourceLineageId}</code>
              </dd>
            </div>
            <div>
              <dt>目标设备</dt>
              <dd>{deviceName(current.targetDeviceId)}</dd>
            </div>
            <div>
              <dt>目标 Agent</dt>
              <dd>{agentName(current.targetAgent)}</dd>
            </div>
            <div>
              <dt>目标工作目录</dt>
              <dd>
                <code>{current.targetCwd}</code>
              </dd>
            </div>
            <div>
              <dt>交接 ID</dt>
              <dd>
                <code>{current.id}</code>
              </dd>
            </div>
          </dl>
          {(current.status === "preflighting" ||
            current.sourcePreflight ||
            current.targetPreflight) && (
            <ul className="handoff-preflight" data-testid="handoff-preflight">
              <li>
                源设备预检：{preflightLabel(current.sourcePreflight)}
                {current.sourcePreflightMessage
                  ? `（${current.sourcePreflightMessage}）`
                  : ""}
              </li>
              <li>
                目标设备预检：{preflightLabel(current.targetPreflight)}
                {current.targetPreflightMessage
                  ? `（${current.targetPreflightMessage}）`
                  : ""}
              </li>
            </ul>
          )}
          {current.status === "failed" && (
            <p className="banner error" role="alert" data-testid="handoff-failure">
              失败码 <code>{current.failureCode || "unknown"}</code>：
              {current.failureMessage ||
                failureLabels[current.failureCode ?? ""] ||
                "交接失败"}
              {current.retryLabel && !current.retryBlocked && (
                <button
                  type="button"
                  data-testid="handoff-retry"
                  disabled={busy}
                  onClick={() => void retry()}
                >
                  {current.retryLabel}
                </button>
              )}
              {current.retryBlocked && (
                <span
                  className="handoff-retry-blocked"
                  data-testid="handoff-retry-blocked"
                >
                  {current.retryBlocked}
                </span>
              )}
            </p>
          )}
          {current.status === "summary_ready" && (
            <div className="handoff-summary" data-testid="handoff-summary">
              <dl>
                <div>
                  <dt>摘要大小</dt>
                  <dd data-testid="handoff-summary-bytes">{bytes} 字节</dd>
                </div>
                <div>
                  <dt>估算 tokens</dt>
                  <dd data-testid="handoff-summary-tokens">{tokens}</dd>
                </div>
                <div>
                  <dt>脱敏条目</dt>
                  <dd data-testid="handoff-summary-redactions">{redactions}</dd>
                </div>
                <div>
                  <dt>摘要技能</dt>
                  <dd data-testid="handoff-summary-skill">
                    <code>{skillVersion || "未知"}</code>
                  </dd>
                </div>
              </dl>
              {summary ? (
                <pre
                  className="handoff-summary-body"
                  data-testid="handoff-summary-body"
                >
                  {summary.body}
                </pre>
              ) : (
                <p className="panel-hint" role="status">
                  正在读取摘要正文…
                </p>
              )}
              <button
                type="button"
                data-testid="handoff-regenerate"
                disabled={busy}
                onClick={() => void regenerate()}
              >
                {busy ? "正在重新生成…" : "重新生成"}
              </button>
              <button
                type="button"
                className="primary"
                data-testid="handoff-confirm"
                disabled={busy}
                onClick={() => void confirm()}
              >
                {busy
                  ? "正在创建目标会话…"
                  : `确认并创建 ${agentName(current.targetAgent)} 会话`}
              </button>
            </div>
          )}
          {current.status === "target_creating" && (
            <p className="panel-hint" role="status" data-testid="handoff-target-progress">
              目标设备正在创建{" "}
              {agentName(current.targetAgent)} 会话、验证注入消息并绑定历史…
            </p>
          )}
          {current.status === "ready" && current.targetLineageId && (
            <p className="handoff-target-link" data-testid="handoff-target-link">
              目标会话已就绪
              {current.targetThreadId ? (
                <>
                  {" "}
                  · <code>{current.targetThreadId}</code>
                </>
              ) : null}
              {onOpenSession && (
                <button
                  type="button"
                  onClick={() => onOpenSession(current.targetLineageId!)}
                >
                  打开目标会话
                </button>
              )}
            </p>
          )}
          {current.cancellable && (
            <button
              type="button"
              data-testid="handoff-cancel"
              disabled={busy}
              onClick={() => void cancel()}
            >
              取消交接
            </button>
          )}
          {polling && (
            <p className="panel-hint" role="status">
              正在轮询交接状态…
            </p>
          )}
        </div>
      )}

      {formOpen && (
        <form
          className="session-handoff-form"
          data-testid="handoff-form"
          onSubmit={(event) => void submit(event)}
        >
          <label>
            目标设备
            <select
              aria-label="目标设备"
              value={deviceId}
              onChange={(event) => {
                requestRef.current = null;
                setDeviceId(event.target.value);
              }}
              disabled={busy}
            >
              <option value="">选择目标设备</option>
              {devices
                .filter((device) => device.status !== "revoked")
                .map((device) => (
                  <option key={device.id} value={device.id}>
                    {device.name || device.id}
                    {device.online ? "" : " · 离线"}
                  </option>
                ))}
            </select>
          </label>
          <label>
            目标 Agent
            <select
              aria-label="目标 Agent"
              value={agent}
              onChange={(event) => {
                requestRef.current = null;
                setAgent(event.target.value as Agent);
              }}
              disabled={busy || targetOptions.length < 2}
            >
              {targetOptions.map((option) => (
                <option key={option} value={option}>
                  {agentName(option)}
                </option>
              ))}
            </select>
          </label>
          <label>
            目标工作区
            {workspaceOptions.length > 0 ? (
              <select
                aria-label="目标工作区"
                value={cwdMode === "workspace" ? workspaceId : "__custom__"}
                onChange={(event) => {
                  requestRef.current = null;
                  workspaceTouch.current = true;
                  setWorkspaceNotice("");
                  const value = event.target.value;
                  if (value === "__custom__") {
                    setCwdMode("custom");
                    setWorkspaceId("");
                    return;
                  }
                  const workspace = workspaceOptions.find(
                    (item) => item.id === value,
                  );
                  setCwdMode("workspace");
                  setWorkspaceId(value);
                  setCwd(workspace?.path ?? "");
                }}
                disabled={busy}
              >
                {workspaceOptions.map((workspace) => (
                  <option key={workspace.id} value={workspace.id}>
                    {workspace.path}
                    {workspace.dirty ? "（有未提交修改）" : ""}
                    {workspace.status && workspace.status !== "ready"
                      ? `（${workspace.status}）`
                      : ""}
                  </option>
                ))}
                <option value="__custom__">自定义路径…</option>
              </select>
            ) : (
              <span className="panel-hint">
                该 Runner 还没有登记的项目工作区。
              </span>
            )}
            {workspaceNotice && (
              <p className="panel-hint" role="status" data-testid="handoff-workspace-notice">
                {workspaceNotice}
              </p>
            )}
          </label>
          {cwdMode === "custom" && (
            <label>
              目标工作目录（绝对路径）
              <input
                aria-label="目标工作目录"
                value={cwd}
                onChange={(event) => {
                  requestRef.current = null;
                  workspaceTouch.current = true;
                  setWorkspaceNotice("");
                  setCwd(event.target.value);
                }}
                list={cwdListId}
                placeholder="/path/to/repo"
                disabled={busy}
              />
              <datalist id={cwdListId}>
                {suggestions.map((path) => (
                  <option key={path} value={path} />
                ))}
              </datalist>
            </label>
          )}
          <button type="submit" className="primary" disabled={busy}>
            {busy ? "正在提交…" : "发起交接"}
          </button>
          <button
            type="button"
            disabled={busy}
            onClick={() => setFormOpen(false)}
          >
            关闭
          </button>
        </form>
      )}

      {error && (
        <p className="banner error" role="alert" data-testid="handoff-error">
          {error}
        </p>
      )}
    </section>
  );
}
