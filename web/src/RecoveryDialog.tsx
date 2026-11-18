import { useEffect } from "react";
import { AlertTriangle, X } from "lucide-react";
import type { StartDevice } from "./HubStartPanel";

/** Recovery is an exceptional, one-shot decision. It belongs in a modal so the
 * operator can choose the target Runner, confirm the risk, and read the server
 * error without scrolling between a warning and a second form. */
export default function RecoveryDialog({
  open,
  devices,
  target,
  onTarget,
  workspacePath,
  confirm,
  onConfirmChange,
  busy,
  error,
  onCancel,
  onConfirm,
}: {
  open: boolean;
  devices: StartDevice[];
  target: string;
  onTarget: (value: string) => void;
  workspacePath: string;
  confirm: boolean;
  onConfirmChange: (value: boolean) => void;
  busy: boolean;
  error: string;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  useEffect(() => {
    if (!open) return;
    const key = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !busy) onCancel();
    };
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  }, [busy, onCancel, open]);

  if (!open) return null;
  return (
    <div
      className="recovery-backdrop"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget && !busy) onCancel();
      }}
    >
      <section
        className="recovery-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="异常恢复"
      >
        <header>
          <div>
            <AlertTriangle size={17} aria-hidden />
            <strong>异常恢复</strong>
          </div>
          <button
            type="button"
            aria-label="关闭异常恢复"
            disabled={busy}
            onClick={onCancel}
          >
            <X size={15} aria-hidden />
          </button>
        </header>
        <p className="recovery-warning">
          旧 Runner 可能仍在执行。恢复不会证明旧进程已停止；检查点仍必须覆盖 Hub
          历史头。
        </p>
        <label className="recovery-target">
          恢复目标 Runner
          <select
            aria-label="恢复目标 Runner"
            value={target}
            onChange={(event) => onTarget(event.target.value)}
            disabled={busy}
          >
            <option value="">选择恢复目标</option>
            {devices.map((device) => (
              <option
                key={device.id}
                value={device.id}
                disabled={
                  !device.online ||
                  device.status === "revoked" ||
                  (device.os !== "windows" && device.os !== "linux")
                }
              >
                {device.name || device.id}
                {device.online ? "" : " · 离线"}
              </option>
            ))}
          </select>
        </label>
        <p className="recovery-workspace">
          工作区：
          <code>{workspacePath || "Runner 将按默认目录准备"}</code>
        </p>
        <label className="recovery-confirm">
          <input
            type="checkbox"
            checked={confirm}
            disabled={busy}
            onChange={(event) => onConfirmChange(event.target.checked)}
          />
          我确认接受旧执行者可能仍存在及外部副作用重复的风险
        </label>
        {!target && <p className="panel-hint">请先选择恢复目标 Runner。</p>}
        {error && (
          <p className="banner error" role="alert">
            {error}
          </p>
        )}
        <footer>
          <button type="button" disabled={busy} onClick={onCancel}>
            取消
          </button>
          <button
            type="button"
            className="primary"
            disabled={busy || !confirm || !target}
            onClick={onConfirm}
          >
            {busy ? "正在恢复…" : "确认恢复到所选 Runner"}
          </button>
        </footer>
      </section>
    </div>
  );
}
