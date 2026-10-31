import { useEffect, useState } from "react";
import { Play } from "lucide-react";
import { api, type Launch, type Session, type Status } from "./api";

const statusLabels: Record<string, string> = {
  opening: "正在打开原生终端…",
  running: "原生终端运行中",
  exited: "原生终端已退出",
  failed: "原生终端启动失败",
  unknown: "原生终端状态未知，请确认原窗口",
};

const POLL_MS = 1500;

// LaunchStatus resumes one session in its native terminal and shows the
// launch state the worker writes back. The terminal view itself arrives in a
// later ticket; this component only reports opening/running/exited/failed.
export default function LaunchStatus({ session }: { session: Session }) {
  const [launch, setLaunch] = useState<Launch>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const launchID = launch?.id ?? "";
  const active = launch?.status === "opening" || launch?.status === "running";

  useEffect(() => {
    if (!active || !launchID) return;
    let cancelled = false;
    const poll = async () => {
      try {
        const result = await api<Status>("/status");
        if (cancelled) return;
        const current = result.launches.find((item) => item.id === launchID);
        if (current) setLaunch(current);
      } catch {
        // Keep the last known status; the next tick may recover.
      }
    };
    const timer = window.setInterval(() => void poll(), POLL_MS);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [active, launchID]);

  const open = async () => {
    setBusy(true);
    setError("");
    try {
      const created = await api<Launch>(
        `/sessions/${encodeURIComponent(session.key)}/open`,
        "POST",
        {},
      );
      setLaunch(created);
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setBusy(false);
    }
  };

  const label = launch ? (statusLabels[launch.status] ?? launch.status) : "";
  return (
    <div className="launch">
      <button
        className="continue"
        disabled={busy}
        onClick={(event) => {
          // The session card itself opens history on click; resuming must not
          // be interpreted as selecting the card.
          event.stopPropagation();
          void open();
        }}
        onKeyDown={(event) => event.stopPropagation()}
        aria-label={`继续会话：${session.title}`}
      >
        <Play size={14} aria-hidden />
        {busy ? "正在打开…" : "继续会话"}
      </button>
      {launch && (
        <p
          className={`launch-status ${launch.status}`}
          role="status"
          data-testid="launch-status"
        >
          {label}
          {launch.status === "failed" && launch.error ? `：${launch.error}` : ""}
        </p>
      )}
      {error && (
        <p className="launch-status failed" role="alert" data-testid="launch-error">
          {error}
        </p>
      )}
    </div>
  );
}
