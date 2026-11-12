import { useEffect, useState } from "react";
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
  affected: { lineageId: string; repoKey: string; title?: string; runIds: string[] }[];
};

// Replacement revokes old authority; it never supplies process-stop evidence.
export default function RuntimeReplacement({
  request,
  onConfirmed,
}: {
  request: ReplacementRequest;
  onConfirmed: () => Promise<void>;
}) {
  const [confirmed, setConfirmed] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [autoStarted, setAutoStarted] = useState(false);
  const expired = Date.parse(request.expiresAt) <= Date.now();
  const submit = async () => {
    if ((request.affected.length > 0 && !confirmed) || expired || busy || request.usedAt) return;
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
      setError(cause instanceof Error ? cause.message : "运行实例替换失败，请刷新状态后重试");
    } finally {
      setBusy(false);
    }
  };
  useEffect(() => {
    if (request.affected.length === 0 && !request.usedAt && !expired && !autoStarted) {
      setAutoStarted(true);
      void submit();
    }
  }, [autoStarted, expired, request.affected.length, request.id, request.usedAt]);

  return (
    <section className="device-card" aria-label="失联运行实例替换">
      <strong>等待确认替换运行实例</strong>
      <p>设备：{request.oldRuntime.deviceId}</p>
      <p>旧实例：{request.oldRuntime.runtimeId} · 代际 {request.oldRuntime.generation}</p>
      <p>新实例：{request.newRuntime.runtimeId}</p>
      <p>确认期限：{new Date(request.expiresAt).toLocaleString()}</p>
      <p>此操作仅撤销旧实例的写权限，不证明旧进程已停止。受影响运行仍可能显示“停止状态未知”。</p>
      <ul aria-label="受影响会话">
        {request.affected.map((item) => (
          <li key={item.lineageId}>
            {item.title || item.lineageId} · {item.repoKey}
            {item.runIds.length > 0 && ` · 运行 ${item.runIds.join(", ")}`}
          </li>
        ))}
      </ul>
      {request.affected.length === 0 && !request.usedAt && !expired && (
        <p role="status">没有受影响的运行，会自动接管新的 Runner 实例…</p>
      )}
      {expired || request.usedAt ? (
        <p role="status">{request.usedAt ? "此请求已处理，请刷新设备状态。" : "此请求已过期，请等待 Runner 重新申请。"}</p>
      ) : request.affected.length > 0 ? (
        <>
          <label>
            <input type="checkbox" checked={confirmed} disabled={busy} onChange={(event) => setConfirmed(event.target.checked)} />
            已核对旧实例、新实例及受影响会话；确认仅替换运行权限
          </label>
          <button type="button" disabled={!confirmed || busy} onClick={() => void submit()}>
            {busy ? "正在确认…" : "确认替换失联运行实例"}
          </button>
        </>
      ) : null}
      {error && <p className="banner error" role="alert">{error}</p>}
    </section>
  );
}
