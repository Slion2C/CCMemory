import { useCallback, useEffect, useRef, useState } from "react";
import { ArrowRightLeft, Play, RefreshCw, Send } from "lucide-react";
import {
  api,
  type DeviceInfo,
  type RepositorySummary,
  type Session,
} from "./api";
import { useLiveRefresh } from "./liveRefresh";
import LiveTerminal from "./LiveTerminal";

type Lease = {
  leaseId: string;
  mode: string;
  epoch: number;
  expiresAt: string;
  runtime: { deviceId: string; runtimeId: string; generation: number };
  runId?: string;
};
type ProtocolState = {
  lineageId: string;
  lease?: Lease;
  recoverable?: boolean;
};
type ProtocolSnapshot = {
  states?: ProtocolState[];
  copies?: { lineageId: string; deviceId: string; nativeKey: string }[];
};

type Run = {
  id: string;
  deviceId: string;
  runtimeId: string;
  nativeKey: string;
  state?: string;
  failureReason?: string;
  ownerVersion?: number;
};
type Transfer = {
  id: string;
  target: Run;
  targetCwd: string;
  phase: string;
  error?: string;
};
type Execution = {
  key: string;
  ownerVersion: number;
  currentRun: string;
  runs: Record<string, Run>;
  transfer?: Transfer;
  inputs?: { id: string; state: string }[];
};
const phases: Record<string, string> = {
  source: "检查源工作区与原生文件",
  target: "检查目标版本、登录与恢复条件",
  stopping: "停止源进程并保存最终记录",
  importing: "导入目标原生会话",
  starting: "启动目标 Agent",
  complete: "接力完成",
  failed: "接力未完成",
};
const states: Record<string, string> = {
  pending: "等待 Runner 确认本地记录",
  starting: "正在启动",
  running: "运行中",
  stopping: "正在停止",
  stopped: "已确认停止",
  not_started: "未取得原生会话，未启动",
  failed: "启动失败，进程已退出",
  stop_unknown: "停止状态未知，禁止接管",
};

export default function RemoteSession({
  session,
  admin,
}: {
  session: Session;
  admin: boolean;
}) {
  const [execution, setExecution] = useState<Execution>();
  const [protocol, setProtocol] = useState<ProtocolState>();
  const [leaseStatus, setLeaseStatus] = useState("正在读取租约");
  const [devices, setDevices] = useState<DeviceInfo[]>([]);
  const [repos, setRepos] = useState<RepositorySummary[]>([]);
  const [target, setTarget] = useState("");
  const [cwd, setCwd] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [loaded, setLoaded] = useState(false);
  const [showTransfer, setShowTransfer] = useState(false);
  const [text, setText] = useState("");
  const queuedID = useRef<string | undefined>(undefined);
  const alive = useRef(true);
  const prefix = `device:${session.deviceId}:`;
  const nativeKey = session.key.startsWith(prefix)
    ? session.key.slice(prefix.length)
    : "";
  const platformKey = `platform-${session.agent}-${session.id}`;
  const loadExecution = useCallback(
    async (isCurrent: () => boolean) => {
      try {
        const all = await api<Execution[]>("/hub/executions");
        if (!isCurrent()) return;
        setExecution(
          all.find((e) =>
            Object.values(e.runs).some((r) => r.nativeKey === nativeKey),
          ),
        );
        setLoaded(true);
        try {
          const snapshot = await api<ProtocolSnapshot>(
            "/hub/protocol/snapshot",
          );
          if (!isCurrent()) return;
          const copy = snapshot.copies?.find(
            (c) => c.nativeKey === nativeKey && c.deviceId === session.deviceId,
          );
          const key =
            all.find((e) =>
              Object.values(e.runs).some((r) => r.nativeKey === nativeKey),
            )?.key ??
            copy?.lineageId ??
            platformKey;
          const state = snapshot.states?.find((s) => s.lineageId === key);
          setProtocol(state);
          setLeaseStatus(
            state?.lease
              ? Date.parse(state.lease.expiresAt) > Date.now()
                ? "上次同步时有效"
                : "上次同步时已过期"
              : "当前无写租约",
          );
        } catch {
          if (isCurrent()) {
            setProtocol(undefined);
            setLeaseStatus("租约信息读取失败，可刷新重试");
          }
        }
      } catch (e) {
        if (isCurrent()) setError(e instanceof Error ? e.message : String(e));
      }
    },
    [nativeKey, session.deviceId, platformKey],
  );
  const loadContext = useCallback(async (isCurrent: () => boolean) => {
    try {
      const [ds, rs] = await Promise.all([
        api<{ devices: DeviceInfo[] }>("/hub/devices"),
        api<{ repositories: RepositorySummary[] }>("/repos"),
      ]);
      if (!isCurrent()) return;
      setDevices(ds.devices);
      setRepos(rs.repositories);
    } catch (e) {
      if (isCurrent()) setError(e instanceof Error ? e.message : String(e));
    }
  }, []);
  useLiveRefresh(loadExecution, "executions");
  useLiveRefresh(loadContext, "devices directory", admin);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, [nativeKey]);
  const act = async (body: unknown, key = execution?.key ?? platformKey) => {
    setBusy(true);
    setError("");
    try {
      const e = await api<Execution>(
        `/hub/executions/${encodeURIComponent(key)}`,
        "POST",
        body,
      );
      if (alive.current) setExecution(e);
      return true;
    } catch (e) {
      if (alive.current) setError(e instanceof Error ? e.message : String(e));
      return false;
    } finally {
      if (alive.current) setBusy(false);
    }
  };
  const run = execution?.runs[execution.currentRun];
  const transfer = execution?.transfer;
  const sourceDevice = devices.find(
    (d) => d.id === (run?.deviceId ?? session.deviceId),
  );
  const deviceName =
    sourceDevice?.name ??
    (run?.deviceId === session.deviceId ? session.deviceName : run?.deviceId) ??
    session.deviceName ??
    "源设备";
  const canStart =
    !execution ||
    ((!transfer || transfer.phase === "complete") &&
      (run?.state === "not_started" ||
        run?.state === "failed" ||
        run?.state === "stopped"));
  const pending = Boolean(transfer && transfer.phase !== "complete");
  const canChooseTarget = !pending || transfer?.phase === "failed";
  const chooseTarget = (id: string) => {
    setTarget(id);
    const w = repos
      .find((r) => r.repoKey === session.repoKey)
      ?.workspaces.find((w) => w.deviceId === id);
    setCwd(w?.cwd ?? "");
  };
  const start = () => {
    if (!sourceDevice?.runtimeId) return;
    void act({
      action: "start",
      run: {
        id: crypto.randomUUID(),
        deviceId: sourceDevice.id,
        runtimeId: sourceDevice.runtimeId,
        nativeKey,
      },
    });
  };
  const handoff = async () => {
    const d = devices.find((d) => d.id === target);
    if (!d?.runtimeId) return;
    const accepted = await act({
      action: "prepare",
      handoffId: crypto.randomUUID(),
      targetCwd: cwd,
      run: {
        id: crypto.randomUUID(),
        deviceId: d.id,
        runtimeId: d.runtimeId,
        nativeKey,
      },
    });
    if (accepted) {
      setShowTransfer(false);
      setTarget("");
      setCwd("");
    }
  };
  const retry = () => {
    if (!transfer) return;
    void act({
      action: "retry",
      handoffId: transfer.id,
      run: { ...transfer.target, id: crypto.randomUUID() },
    });
  };
  const enqueue = async () => {
    queuedID.current ??= crypto.randomUUID();
    if (
      await act({
        action: "queue_input",
        inputId: queuedID.current,
        inputText: text + "\r",
      })
    ) {
      setText("");
      queuedID.current = undefined;
    }
  };
  return (
    <div className="remote-session">
      <div className="remote-summary">
        <div>
          <strong>
            {run
              ? `${deviceName} · ${states[run.state ?? ""] ?? run.state}`
              : "尚未启动受管会话"}
          </strong>
          <p>
            {run?.state === "running"
              ? `正在远程查看设备 ${deviceName} 的终端；执行仍在该设备。`
              : "关闭网页不会结束 Agent。只管理由 AgentRepo 启动的进程。"}
          </p>
        </div>
        <div className="remote-actions">
          {admin && loaded && canStart && (
            <button
              className="primary"
              disabled={busy || !sourceDevice?.online || !nativeKey}
              onClick={start}
            >
              <Play size={15} />
              {run?.state === "stopped"
                ? `在 ${deviceName} 再次启动`
                : `在 ${deviceName} 启动`}
            </button>
          )}
          {admin &&
            run &&
            (run.state === "running" || run.state === "stopped") &&
            canChooseTarget && (
              <button
                disabled={busy}
                onClick={() => setShowTransfer(!showTransfer)}
              >
                <ArrowRightLeft size={15} />
                接力到其他设备
              </button>
            )}
        </div>
      </div>
      {run?.state === "stopped" && (
        <p className="panel-hint">
          本次受管运行已结束，终端已关闭。可在本机再次启动以继续原会话，也可接力到其他设备；会话历史仍可查看。
        </p>
      )}
      <section className="session-lease" aria-label="会话租约">
        <div className="session-lease-heading">
          <strong>会话租约</strong>
          <span>{leaseStatus}</span>
          <button
            disabled={busy}
            onClick={() => void loadExecution(() => alive.current)}
            aria-label="刷新会话租约"
          >
            <RefreshCw size={14} />
            刷新
          </button>
        </div>
        {protocol?.lease && (
          <>
            <dl>
              <div>
                <dt>类型</dt>
                <dd>
                  {protocol.lease.mode === "managed"
                    ? "管理租约（managed）"
                    : protocol.lease.mode === "observed"
                      ? "观察租约（observed）"
                      : protocol.lease.mode}
                </dd>
              </div>
              <div>
                <dt>持有设备</dt>
                <dd>
                  {devices.find(
                    (d) => d.id === protocol.lease?.runtime.deviceId,
                  )?.name ?? protocol.lease.runtime.deviceId}
                </dd>
              </div>
              <div>
                <dt>到期时间</dt>
                <dd>
                  {new Date(protocol.lease.expiresAt).toLocaleString("zh-CN")}
                </dd>
              </div>
            </dl>
            <p>
              {protocol.lease.mode === "managed"
                ? "此租约关联受管运行，允许 Runner 同步历史。进程是否运行以上方运行状态为准。"
                : "此租约允许 Runner 观察并同步原生会话历史，不表示 Agent 已由 AgentRepo 启动。"}
            </p>
            <details>
              <summary>租约详情</summary>
              <dl>
                <div>
                  <dt>租约 ID</dt>
                  <dd>{protocol.lease.leaseId}</dd>
                </div>
                <div>
                  <dt>租约轮次</dt>
                  <dd>{protocol.lease.epoch}</dd>
                </div>
                <div>
                  <dt>Runtime</dt>
                  <dd>
                    {protocol.lease.runtime.runtimeId} · 第{" "}
                    {protocol.lease.runtime.generation} 代
                  </dd>
                </div>
                {protocol.lease.runId && (
                  <div>
                    <dt>关联运行</dt>
                    <dd>{protocol.lease.runId}</dd>
                  </div>
                )}
              </dl>
            </details>
          </>
        )}
        {!protocol?.lease && (
          <p>写租约与运行状态分别记录。没有写租约不代表进程已经停止。</p>
        )}
      </section>
      {run?.failureReason === "version_incompatible" && (
        <p className="transfer-error">
          上次启动因缺少会话占用确认被阻止，可重新启动。
        </p>
      )}
      {error && (
        <p className="banner error" role="alert">
          {error}
        </p>
      )}
      {!admin && !execution && (
        <p className="panel-hint">请管理员先启动受管会话。</p>
      )}
      {showTransfer && canChooseTarget && (
        <form
          className="transfer-form"
          onSubmit={(e) => {
            e.preventDefault();
            void handoff();
          }}
        >
          <h3>选择接力目标</h3>
          <p>
            两端须处于同一 Git commit
            且工作区干净。不会传输代码或更新分支；预检失败会保留源端运行。
          </p>
          <label>
            目标设备
            <select
              value={target}
              onChange={(e) => chooseTarget(e.target.value)}
              required
            >
              <option value="">请选择设备</option>
              {devices
                .filter((d) => d.id !== run?.deviceId && d.status !== "revoked")
                .map((d) => (
                  <option
                    key={d.id}
                    value={d.id}
                    disabled={!d.online || d.os !== "windows"}
                  >
                    {d.name || d.id}
                    {!d.online
                      ? " · 离线"
                      : d.os !== "windows"
                        ? " · 不支持受管执行"
                        : ""}
                  </option>
                ))}
            </select>
          </label>
          <label>
            目标工作目录
            <input
              value={cwd}
              onChange={(e) => setCwd(e.target.value)}
              required
              placeholder="例如 E:\\project\\my-repo"
            />
          </label>
          <button className="primary" disabled={busy || !target || !cwd}>
            预检通过后开始接力
          </button>
        </form>
      )}
      {transfer && (
        <div className="transfer-progress" role="status" aria-live="polite">
          <strong>{phases[transfer.phase] ?? transfer.phase}</strong>
          <p>
            {transfer.phase === "complete"
              ? `执行已迁移到 ${deviceName}。`
              : `目标：${devices.find((d) => d.id === transfer.target.deviceId)?.name ?? transfer.target.deviceId} · ${transfer.targetCwd}`}
          </p>
          {transfer.error && <p className="transfer-error">{transfer.error}</p>}
          {transfer.phase === "failed" && admin && (
            <button
              disabled={busy || run?.state === "stop_unknown"}
              onClick={retry}
            >
              <RefreshCw size={15} />
              按原交接重试
            </button>
          )}
        </div>
      )}
      {pending && admin && (
        <form
          className="transfer-input"
          onSubmit={(e) => {
            e.preventDefault();
            void enqueue();
          }}
        >
          <label>
            接力后发送
            <textarea
              value={text}
              onChange={(e) => {
                setText(e.target.value);
                queuedID.current = undefined;
              }}
              maxLength={16000}
              placeholder="输入会保存在 Hub，目标运行就绪后按顺序发送。"
            />
          </label>
          <button disabled={busy || !text.trim()}>
            <Send size={15} />
            保存到输入队列
          </button>
          <span role="status">
            {execution?.inputs?.filter((i) => i.state !== "delivered").length ??
              0}{" "}
            条待确认
          </span>
        </form>
      )}
      {run?.state === "running" && execution && (
        <LiveTerminal
          key={run.id}
          launchId={run.id}
          remotePath={`/api/hub/executions/${encodeURIComponent(execution.key)}/terminal`}
        />
      )}
      {run?.state === "stop_unknown" && (
        <p className="panel-hint">
          源进程停止情况尚未确认。重新上线不会自动释放运行权，也不能强制在另一设备启动。
        </p>
      )}
    </div>
  );
}
