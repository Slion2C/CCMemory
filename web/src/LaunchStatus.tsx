import { useRef, useState } from "react";
import { Play, ShieldCheck, SquareTerminal } from "lucide-react";
import { ApiError, type Launch, type Session } from "./api";
import {
  acknowledgeLaunch,
  fetchLaunch,
  isActiveLaunch,
  launchStatusLabels,
  mergeLaunch,
  openSession,
  pickSessionLaunch,
} from "./launches";

type Props = {
  session: Session;
  /** Polled /api/status view; the App owns the single poll loop. */
  launches: Launch[];
  /** Open the right-hand panel on this session (its terminal tab). */
  onViewTerminal?: () => void;
};

// LaunchStatus resumes one session in its terminal and shows the launch state
// the worker writes back. A launch started before this page loaded is resolved
// from the shared /api/status view, so a reload cannot hide a running terminal
// or offer to launch it again.
//
// Ticket #12: while a launch is opening/running the open button is disabled, so
// a double click cannot even ask for a second worker; the server would answer
// 409 with the existing launch ID anyway. An unknown launch keeps the button
// disabled until the user confirms the original process is gone.
export default function LaunchStatus({ session, launches, onViewTerminal }: Props) {
  const [local, setLocal] = useState<Launch>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  // busyRef is synchronous: two click events fired before React re-renders must
  // still produce one request, not two racing opens.
  const busyRef = useRef(false);
  const launch = mergeLaunch(local, pickSessionLaunch(launches, session));
  const active = launch ? isActiveLaunch(launch) : false;
  const unknown = launch?.status === "unknown";
  const canOpen = !busy && !active && !unknown;

  const open = async () => {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError("");
    try {
      const created = await openSession(session.key);
      setLocal(created);
      // The panel is the only surface: opening a session never falls back to a
      // native window, so show the terminal tab immediately.
      onViewTerminal?.();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
      if (cause instanceof ApiError && cause.launchId) {
        // Someone else (another tab, another click) already owns this session:
        // show that launch instead of asking the server again.
        const found = await fetchLaunch(cause.launchId);
        if (found) setLocal(found);
      }
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  };

  // Acknowledge clears only the unknown state. The server refuses while the
  // worker still holds the session lock, and it never kills a process.
  const acknowledge = async () => {
    if (!launch || busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError("");
    try {
      await acknowledgeLaunch(launch.id);
      const found = await fetchLaunch(launch.id);
      setLocal(found ?? { ...launch, status: "exited", error: undefined });
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  };

  const label = launch ? launchStatusLabels[launch.status] : "";
  const openLabel = busy
    ? "正在打开…"
    : active
      ? "终端已打开"
      : "继续会话";
  return (
    <div className="launch">
      <div className="launch-actions">
        <button
          className="continue"
          disabled={!canOpen}
          data-testid="continue-session"
          title={
            active
              ? "此会话已有由 AgentRepo 启动的终端"
              : unknown
                ? "请先确认原终端进程已退出并解除"
                : undefined
          }
          onClick={(event) => {
            // The session card itself opens the panel on click; resuming must
            // not be interpreted as selecting the card.
            event.stopPropagation();
            void open();
          }}
          onKeyDown={(event) => event.stopPropagation()}
          aria-label={`继续会话：${session.title}`}
        >
          <Play size={14} aria-hidden />
          {openLabel}
        </button>
        {launch && isActiveLaunch(launch) && onViewTerminal && (
          <button
            type="button"
            className="view-terminal"
            data-testid="open-terminal"
            onClick={(event) => {
              event.stopPropagation();
              onViewTerminal();
            }}
            onKeyDown={(event) => event.stopPropagation()}
          >
            <SquareTerminal size={14} aria-hidden />
            在面板中查看终端
          </button>
        )}
        {unknown && (
          <button
            type="button"
            className="acknowledge"
            data-testid="acknowledge-launch"
            disabled={busy}
            onClick={(event) => {
              event.stopPropagation();
              void acknowledge();
            }}
            onKeyDown={(event) => event.stopPropagation()}
          >
            <ShieldCheck size={14} aria-hidden />
            确认原终端已关闭并解除
          </button>
        )}
      </div>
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
      {unknown && (
        <p className="launch-hint" data-testid="unknown-hint">
          只在确认原终端进程已经退出后才解除；如果进程仍在运行，请先在网页终端中退出。
          解除不会结束任何进程。
        </p>
      )}
      {error && (
        <p className="launch-status failed" role="alert" data-testid="launch-error">
          {error}
        </p>
      )}
      <p className="launch-scope" data-testid="launch-scope">
        仅管理由 AgentRepo 启动的终端；在 AgentRepo 之外启动的终端不在互斥保护范围内。
      </p>
    </div>
  );
}
