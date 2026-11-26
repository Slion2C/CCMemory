import { useEffect } from "react";
import { X } from "lucide-react";

import RuntimeReplacement, {
  type ReplacementRequest,
} from "./RuntimeReplacement";

export default function RuntimeReplacementDialog({
  open,
  request,
  onClose,
  onConfirmed,
  onOpenSession,
}: {
  open: boolean;
  request: ReplacementRequest | null;
  onClose: () => void;
  onConfirmed: () => Promise<void>;
  onOpenSession?: (lineageId: string) => void;
}) {
  useEffect(() => {
    if (!open) return;
    const key = (event: KeyboardEvent) => {
      if (event.key === "Escape") onClose();
    };
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  }, [onClose, open]);

  if (!open || !request) return null;
  return (
    <div
      className="recovery-backdrop"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget) onClose();
      }}
    >
      <section
        className="recovery-dialog replacement-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="运行实例替换"
      >
        <header>
          <div>
            <strong>运行实例替换</strong>
          </div>
          <button type="button" aria-label="关闭运行实例替换" onClick={onClose}>
            <X size={15} aria-hidden />
          </button>
        </header>
        <p className="recovery-warning">
          启动被 fencing 拒绝。旧 Runner
          实例仍可能持有运行权限，确认替换后才能继续启动。
        </p>
        <RuntimeReplacement
          request={request}
          onOpenSession={
            onOpenSession
              ? (lineageId) => {
                  onOpenSession(lineageId);
                  onClose();
                }
              : undefined
          }
          onConfirmed={async () => {
            await onConfirmed();
            onClose();
          }}
        />
      </section>
    </div>
  );
}
