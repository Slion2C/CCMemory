import { useState } from "react";
import { api } from "./api";

type Runtime = {
  deviceId: string;
  runtimeId: string;
  generation: number;
  machineId: string;
};
export type ReplacementRequest = {
  id: string;
  oldRuntime: Runtime;
  newRuntime: Runtime;
  expiresAt: string;
  usedAt?: string;
  affected: {
    lineageId: string;
    repoKey: string;
    title?: string;
    runIds: string[];
  }[];
};

// Replacement revokes old authority; it never supplies process-stop evidence.
export default function RuntimeReplacement({
  request,
  onConfirmed,
  onOpenSession,
}: {
  request: ReplacementRequest;
  onConfirmed: () => Promise<void>;
  onOpenSession?: (lineageId: string) => void;
}) {
  const [confirmed, setConfirmed] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const expired = Date.parse(request.expiresAt) <= Date.now();
  const remainingMinutes = Math.ceil(
    (Date.parse(request.expiresAt) - Date.now()) / 60000,
  );
  const remainingLabel =
    remainingMinutes > 0 ? `约 ${remainingMinutes} 分钟后失效` : "已过期";
  const canOpenAffected = !!onOpenSession && !expired && !request.usedAt;
  const submit = async () => {
    if (!confirmed || expired || busy || request.usedAt) return;
    setBusy(true);
    setError("");
    try {
      await api("/hub/protocol/actions", "POST", {
        version: 1,
        action: "runtime.replacement.confirm",
        requestId: `replacement-${request.id}`,
        replacement: {
          id: request.id,
          oldRuntime: request.oldRuntime,
          newRuntime: request.newRuntime,
        },
      });
      await onConfirmed();
    } catch (cause) {
      setConfirmed(false);
      setError(
        cause instanceof Error
          ? cause.message
          : "运行实例替换失败，请刷新状态后重试",
      );
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="device-card" aria-label="失联运行实例替换">
      <header className="replacement-head">
        <strong>等待确认替换运行实例</strong>
        <span className="replacement-badge">需人工确认</span>
      </header>
      <p>设备：{request.oldRuntime.deviceId}</p>
      <p>
        旧实例：{request.oldRuntime.runtimeId} · 代际{" "}
        {request.oldRuntime.generation}
      </p>
      <p>新实例：{request.newRuntime.runtimeId}</p>
      <p>
        确认期限：{new Date(request.expiresAt).toLocaleString()}（
        {remainingLabel}）
      </p>
      <p>
        此操作仅撤销旧实例的写权限，不证明旧进程已停止。受影响运行仍可能显示“停止状态未知”。
      </p>
      <ul aria-label="受影响会话">
        {request.affected.map((item) => (
          <li key={item.lineageId}>
            <span>
              {item.title || item.lineageId} · {item.repoKey}
              {item.runIds.length > 0 && ` · 运行 ${item.runIds.join(", ")}`}
            </span>
            {canOpenAffected && (
              <button
                type="button"
                className="replacement-open-session"
                onClick={() => onOpenSession?.(item.lineageId)}
              >
                打开会话：{item.title || item.lineageId}
              </button>
            )}
          </li>
        ))}
      </ul>
      {expired || request.usedAt ? (
        <p role="status">
          {request.usedAt
            ? "此请求已处理，请刷新设备状态。"
            : "此请求已过期，请等待 Runner 重新申请。"}
        </p>
      ) : (
        <>
          <label>
            <input
              type="checkbox"
              checked={confirmed}
              disabled={busy}
              onChange={(event) => setConfirmed(event.target.checked)}
            />
            已核对旧实例、新实例及受影响会话；确认仅替换运行权限
          </label>
          <button
            type="button"
            disabled={!confirmed || busy}
            onClick={() => void submit()}
          >
            {busy ? "正在确认…" : "确认替换失联运行实例"}
          </button>
        </>
      )}
      {error && (
        <p className="banner error" role="alert">
          {error}
        </p>
      )}
    </section>
  );
}
