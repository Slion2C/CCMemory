import { useEffect, useId, useRef, useState, type FormEvent } from "react";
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
  type DeviceInfo,
  type Handoff,
  type HandoffStatus,
  type HandoffSummary,
} from "./api";

/** A native session location that can suggest an absolute target cwd. */
type CwdCandidate = { deviceId: string; cwd: string; present: boolean };

type Props = {
  admin: boolean;
  sessionId: string;
  devices: DeviceInfo[];
  candidates: CwdCandidate[];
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

const activeStatuses = new Set<HandoffStatus>([
  "requested",
  "preflighting",
  "stopping",
  "summarizing",
  "summary_ready",
  "target_creating",
]);

const cancellableStatuses = new Set<HandoffStatus>([
  "requested",
  "preflighting",
  "stopping",
  "summarizing",
  "summary_ready",
]);

const failureLabels: Record<string, string> = {
  preflight_failed: "预检未通过",
  stop_failed: "停止源会话失败",
  summarize_timeout: "摘要运行超时",
  summarize_invalid: "摘要结构不合规",
  target_unavailable: "目标设备或 Agent 不可用",
  target_create_failed: "目标会话创建失败",
  target_bind_failed: "目标会话绑定失败",
};

/** Retry copy must match the server's RetryPlan: not every failed record can
 * be retried, and a target creation failure can only be retried when the
 * device proved whether a native thread exists. */
type RetryAction = { label: string; blocked?: string };

const retryActionFor = (record: Handoff): RetryAction | null => {
  switch (record.failureCode) {
    case "preflight_failed":
      return { label: "重新预检" };
    case "stop_failed":
      return { label: "重试停止源会话" };
    case "summarize_timeout":
    case "summarize_invalid":
      return { label: "用同一源码切点重试摘要" };
    case "target_unavailable":
      return { label: "重新预检后重试" };
    case "target_bind_failed":
      return { label: "用同一原生会话重试绑定" };
    case "target_create_failed":
      switch (record.targetCreateProof) {
        case "thread_exists":
          return { label: "用同一原生会话重试绑定" };
        case "not_started":
          return { label: "重试创建目标会话" };
        default:
          return {
            label: "重试创建目标会话",
            blocked: "无法证明目标会话未启动，交接保持锁定",
          };
      }
    default:
      return null;
  }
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
  devices,
  candidates,
  onOpenSession,
}: Props) {
  const [current, setCurrent] = useState<Handoff | null>(null);
  const [summary, setSummary] = useState<HandoffSummary | null>(null);
  const [formOpen, setFormOpen] = useState(false);
  const [deviceId, setDeviceId] = useState("");
  const [cwd, setCwd] = useState("");
  const [agent, setAgent] = useState("codex");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const requestRef = useRef<string | null>(null);
  const cwdListId = useId();

  useEffect(() => {
    let cancelled = false;
    setCurrent(null);
    setSummary(null);
    setFormOpen(false);
    setDeviceId("");
    setCwd("");
    setError("");
    requestRef.current = null;
    listHandoffs(sessionId)
      .then((records) => {
        if (cancelled) return;
        setCurrent(
          records.find((item) => activeStatuses.has(item.status)) ??
            records[0] ??
            null,
        );
      })
      .catch((cause) => {
        if (!cancelled) setError(describe(cause));
      });
    return () => {
      cancelled = true;
    };
  }, [sessionId]);

  const status = current?.status;
  const polling = !!status && activeStatuses.has(status);

  useEffect(() => {
    if (!current || !activeStatuses.has(current.status)) return;
    const id = current.id;
    let cancelled = false;
    const timer = window.setInterval(() => {
      fetchHandoff(id)
        .then((next) => {
          if (!cancelled) setCurrent(next);
        })
        .catch((cause) => {
          if (!cancelled) setError(describe(cause));
        });
    }, 2000);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [current?.id, current?.status]);

  useEffect(() => {
    if (!current || current.status !== "summary_ready") {
      setSummary(null);
      return;
    }
    const id = current.id;
    let cancelled = false;
    fetchHandoffSummary(id)
      .then((next) => {
        if (!cancelled) setSummary(next);
      })
      .catch((cause) => {
        if (!cancelled) setError(describe(cause));
      });
    return () => {
      cancelled = true;
    };
  }, [current?.id, current?.status]);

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
    setBusy(true);
    setError("");
    // Reuse one idempotency key until the request succeeds, so a retry after a
    // lost response resolves to the same record.
    requestRef.current ??= `handoff-${crypto.randomUUID()}`;
    try {
      const created = await createHandoff({
        sourceLineageId: sessionId,
        targetDeviceId: deviceId,
        targetCwd: cwd.trim(),
        targetAgent: agent,
        requestId: requestRef.current,
      });
      setCurrent(created);
      setFormOpen(false);
      requestRef.current = null;
    } catch (cause) {
      setError(describe(cause));
    } finally {
      setBusy(false);
    }
  };

  const cancel = async () => {
    if (!current || busy) return;
    setBusy(true);
    setError("");
    try {
      setCurrent(await cancelHandoff(current.id));
    } catch (cause) {
      setError(describe(cause));
      if (cause instanceof ApiError && cause.status === 409) {
        // The handoff advanced while this view was open; show the latest state.
        try {
          setCurrent(await fetchHandoff(current.id));
        } catch {
          /* keep the conflict message */
        }
      }
    } finally {
      setBusy(false);
    }
  };

  const confirm = async () => {
    if (!current || busy) return;
    setBusy(true);
    setError("");
    try {
      setCurrent(await confirmHandoff(current.id));
    } catch (cause) {
      setError(describe(cause));
      if (cause instanceof ApiError && cause.status === 409) {
        try {
          setCurrent(await fetchHandoff(current.id));
        } catch {
          /* keep the conflict message */
        }
      }
    } finally {
      setBusy(false);
    }
  };

  const retry = async () => {
    if (!current || busy) return;
    setBusy(true);
    setError("");
    try {
      setCurrent(await retryHandoff(current.id));
    } catch (cause) {
      setError(describe(cause));
    } finally {
      setBusy(false);
    }
  };

  const regenerate = async () => {
    if (!current || busy) return;
    setBusy(true);
    setError("");
    try {
      setCurrent(await regenerateHandoff(current.id));
      setSummary(null);
    } catch (cause) {
      setError(describe(cause));
      if (cause instanceof ApiError && cause.status === 409) {
        try {
          setCurrent(await fetchHandoff(current.id));
        } catch {
          /* keep the conflict message */
        }
      }
    } finally {
      setBusy(false);
    }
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
  const retryAction = current ? retryActionFor(current) : null;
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
      <p className="panel-hint">
        在目标设备上创建一个属于其他 Agent
        的新会话。摘要生成后可在此预览全文、重新生成；确认后目标设备会创建 Codex
        会话并回填历史。
      </p>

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
              {retryAction && !retryAction.blocked && (
                <button
                  type="button"
                  data-testid="handoff-retry"
                  disabled={busy}
                  onClick={() => void retry()}
                >
                  {retryAction.label}
                </button>
              )}
              {retryAction?.blocked && (
                <span
                  className="handoff-retry-blocked"
                  data-testid="handoff-retry-blocked"
                >
                  {retryAction.blocked}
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
                {busy ? "正在创建目标会话…" : "确认并创建 Codex 会话"}
              </button>
            </div>
          )}
          {current.status === "target_creating" && (
            <p className="panel-hint" role="status" data-testid="handoff-target-progress">
              目标设备正在创建 Codex 会话、验证注入消息并绑定历史…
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
          {cancellableStatuses.has(current.status) && (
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
                setAgent(event.target.value);
              }}
              disabled={busy}
            >
              <option value="codex">Codex</option>
            </select>
          </label>
          <label>
            目标工作目录（绝对路径）
            <input
              aria-label="目标工作目录"
              value={cwd}
              onChange={(event) => {
                requestRef.current = null;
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
