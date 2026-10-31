import { useCallback, useEffect, useState } from "react";
import { Play, SquareTerminal } from "lucide-react";
import { api, type Launch, type Session, type Status } from "./api";
import LiveTerminal from "./LiveTerminal";

const statusLabels: Record<string, string> = {
  opening: "正在打开原生终端…",
  running: "原生终端运行中",
  exited: "原生终端已退出",
  failed: "原生终端启动失败",
  unknown: "原生终端状态未知，请确认原窗口",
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
export default function LaunchStatus({ session }: { session: Session }) {
  const [launch, setLaunch] = useState<Launch>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [terminalOpen, setTerminalOpen] = useState(false);
  const launchID = launch?.id ?? "";
  const active = launch?.status === "opening" || launch?.status === "running";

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

  const closeTerminal = useCallback(() => setTerminalOpen(false), []);

  const label = launch ? (statusLabels[launch.status] ?? launch.status) : "";
  return (
    <div className="launch">
      <div className="launch-actions">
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
        {launch && active && (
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
      {error && (
        <p className="launch-status failed" role="alert" data-testid="launch-error">
          {error}
        </p>
      )}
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
