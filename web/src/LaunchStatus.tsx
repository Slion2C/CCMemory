import { useCallback, useEffect, useRef, useState } from "react";
import { Play, ShieldCheck, SquareTerminal } from "lucide-react";
import { ApiError, api, type Launch, type Session, type Status } from "./api";
import LiveTerminal from "./LiveTerminal";

const statusLabels: Record<string, string> = {
  opening: "正在打开原生终端…",
  running: "原生终端运行中",
  exited: "原生终端已退出",
  failed: "原生终端启动失败",
  unknown: "原生终端状态未知：最后一次记录为打开/运行，但已找不到该窗口",
};

const POLL_MS = 1500;

// pickLaunch prefers a live launch for this session, then the newest record.
// The status list is ordered oldest first, so the last match is newest.
function pickLaunch(launches: Launch[], key: string): Launch | undefined {
  const matches = launches.filter((launch) => launch.key === key);
  const active = matches.filter(
    (launch) => launch.status === "opening" || launch.status === "running",
  );
  return (active.length > 0 ? active : matches).at(-1);
}

// LaunchStatus resumes one session in its native terminal and shows the
// launch state the worker writes back. It also discovers an already-running
// launch for the same session (for example after a page reload) so the live
// terminal can be reopened without starting a second process.
//
// Ticket #12: while a launch is opening/running the open button is disabled, so
// a double click cannot even ask for a second worker; the server would answer
// 409 with the existing launch ID anyway. An unknown launch keeps the button
// disabled until the user confirms the original window is gone.
export default function LaunchStatus({ session }: { session: Session }) {
  const [launch, setLaunch] = useState<Launch>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [terminalOpen, setTerminalOpen] = useState(false);
  // busyRef is synchronous: two click events fired before React re-renders must
  // still produce one request, not two racing opens.
  const busyRef = useRef(false);
  const launchID = launch?.id ?? "";
  const active = launch?.status === "opening" || launch?.status === "running";
  const unknown = launch?.status === "unknown";
  const canOpen = !busy && !active && !unknown;

  // Adopt the authoritative record from /api/status by ID. Used after a 409 and
  // after acknowledging, so the card always reflects the server's view.
  const adopt = useCallback(async (id: string): Promise<Launch | undefined> => {
    try {
      const result = await api<Status>("/status");
      const found = result.launches.find((item) => item.id === id);
      if (found) setLaunch(found);
      return found;
    } catch {
      return undefined;
    }
  }, []);

  // Discover a launch created before this page loaded. A reload must not hide
  // the running native terminal or offer to launch it again.
  useEffect(() => {
    let cancelled = false;
    api<Status>("/status")
      .then((result) => {
        if (cancelled) return;
        const found = pickLaunch(result.launches, session.key);
        if (found) setLaunch((current) => current ?? found);
      })
      .catch(() => {
        // The regular status poll and manual actions retry later.
      });
    return () => {
      cancelled = true;
    };
  }, [session.key]);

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
    if (busyRef.current) return;
    busyRef.current = true;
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
      if (cause instanceof ApiError && cause.launchId) {
        // Someone else (another tab, another click) already owns this session:
        // show that launch instead of asking the server again.
        await adopt(cause.launchId);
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
      await api(`/launches/${encodeURIComponent(launch.id)}/acknowledge`, "POST", {
        confirmed: true,
      });
      const found = await adopt(launch.id);
      if (!found) {
        setLaunch({ ...launch, status: "exited", error: undefined });
      }
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  };

  const closeTerminal = useCallback(() => setTerminalOpen(false), []);

  const label = launch ? (statusLabels[launch.status] ?? launch.status) : "";
  const openLabel = busy
    ? "正在打开…"
    : active
      ? "原生终端已打开"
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
              ? "此会话已有由 AgentRepo 打开的原生终端"
              : unknown
                ? "请先确认原终端已关闭并解除"
                : undefined
          }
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
          {openLabel}
        </button>
        {launch?.status === "running" && (
          <button
            type="button"
            className="view-terminal"
            data-testid="open-terminal"
            onClick={(event) => {
              event.stopPropagation();
              setTerminalOpen(true);
            }}
            onKeyDown={(event) => event.stopPropagation()}
          >
            <SquareTerminal size={14} aria-hidden />
            查看实时终端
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
          只在确认原终端窗口已经关闭后才解除；如果窗口仍在运行，请先在窗口中退出。
          解除不会结束任何进程。
        </p>
      )}
      {error && (
        <p className="launch-status failed" role="alert" data-testid="launch-error">
          {error}
        </p>
      )}
      <p className="launch-scope" data-testid="launch-scope">
        仅管理由 AgentRepo 打开的终端；在 AgentRepo 之外启动的终端不在互斥保护范围内。
      </p>
      {terminalOpen && launch && (
        <div
          className="terminal-overlay"
          role="dialog"
          aria-label="实时终端"
          data-testid="terminal-dialog"
          onClick={(event) => event.stopPropagation()}
          onKeyDown={(event) => event.stopPropagation()}
        >
          <div className="terminal-panel">
            <header className="terminal-head">
              <div>
                <h2>实时终端</h2>
                <p>{session.title}</p>
              </div>
              <button
                type="button"
                onClick={closeTerminal}
                data-testid="close-terminal"
                aria-label="关闭实时终端"
              >
                关闭终端
              </button>
            </header>
            <LiveTerminal launchId={launch.id} />
          </div>
        </div>
      )}
    </div>
  );
}
