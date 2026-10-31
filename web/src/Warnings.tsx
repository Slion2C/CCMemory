import { X } from "lucide-react";

type Props = {
  warnings: string[];
  onDismiss: () => void;
};

/**
 * Scan warnings shared by both Agents. The banner is deliberately a normal
 * block above the session list: a broken native file must never hide the
 * sessions that are still readable. Dismissing hides the current set; a later
 * refresh that discovers different warnings shows the banner again.
 */
export default function Warnings({ warnings, onDismiss }: Props) {
  if (warnings.length === 0) return null;
  return (
    <section
      className="warnings"
      role="status"
      aria-label="扫描提示"
      data-testid="scan-warnings"
    >
      <div className="warnings-head">
        <strong>扫描提示（{warnings.length}）</strong>
        <button
          type="button"
          className="warnings-dismiss"
          onClick={onDismiss}
          aria-label="忽略扫描提示"
        >
          <X size={14} aria-hidden />
          忽略
        </button>
      </div>
      <ul>
        {warnings.map((warning, index) => (
          <li key={index}>{warning}</li>
        ))}
      </ul>
      <p className="warnings-hint">
        以上内容已跳过，不影响其他会话的浏览、刷新与管理；原生文件保持只读。
      </p>
    </section>
  );
}
