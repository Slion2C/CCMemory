import { useEffect, useMemo, useState } from "react";
import { Play, ShieldCheck, X } from "lucide-react";
import { ApiError, agentName, type Launch, type Session } from "./api";
import ChatView from "./ChatView";
import HistoryView from "./HistoryView";
import LiveTerminal from "./LiveTerminal";
import RemoteSession from "./RemoteSession";
import {
  acknowledgeLaunch,
  fetchLaunch,
  isActiveLaunch,
  launchStatusLabels,
  mergeLaunch,
  openSession,
  pickSessionLaunch,
} from "./launches";

type Tab = "terminal" | "chat" | "history";

type Props = {
  remote?: boolean;
  admin?: boolean;
  /** Catalog session; absent for a bare launch that has no row yet. */
  session?: Session;
  /** Bare launch from a new session or the recent-launch list. */
  launch?: Launch;
  /** Polled /api/status view; the App owns the single poll loop. */
  launches: Launch[];
  onClose: () => void;
};

/**
 * The right-hand workspace, beside the session navigation. It hosts
 * the embedded terminal (default tab) and the read-only history for a catalog
 * session. There is no backdrop, no aria-modal and no focus trap; the terminal
 * stays in the page layout and closing the panel never stops the launch.
 */
export default function SessionPanel({
  remote = false,
  admin = false,
  session,
  launch: bare,
  launches,
  onClose,
}: Props) {
  const [tab, setTab] = useState<Tab>("terminal");
  // The chat pane is mounted on first use and then kept alive, so a panel that
  // never opens it costs no transcript stream and no duplicate DOM.
  const [chatMounted, setChatMounted] = useState(false);
  const [local, setLocal] = useState<Launch>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const discovered = useMemo(() => {
    if (session) return pickSessionLaunch(launches, session);
    if (!bare) return undefined;
    return launches.find((item) => item.id === bare.id) ?? bare;
  }, [launches, session, bare]);
  const launch = mergeLaunch(local, discovered);
  const target = session?.key ?? bare?.id ?? "";

  // A new target starts on the terminal tab; panel-local action state must not
  // leak from the previous session.
  useEffect(() => {
    setTab("terminal");
    setChatMounted(false);
    setLocal(undefined);
    setError("");
  }, [target]);

  // Escape collapses the panel, but xterm owns Escape while focus is inside the
  // terminal (and a modal dialog owns it while one is open).
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || event.defaultPrevented) return;
      const targetElement = event.target as HTMLElement | null;
      if (targetElement?.closest?.(".terminal-host")) return;
      if (document.querySelector('[aria-modal="true"]')) return;
      onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  const active = launch ? isActiveLaunch(launch) : false;
  const running = launch?.status === "running";
  const unknown = launch?.status === "unknown";
  const canOpen = Boolean(session) && !active && !unknown && !busy;

  const open = async () => {
    if (!session || busy) return;
    setBusy(true);
    setError("");
    try {
      setLocal(await openSession(session.key));
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
      if (cause instanceof ApiError && cause.launchId) {
        // The session is already owned by another launch (another tab or a
        // double click): show that terminal instead of starting a second one.
        const found = await fetchLaunch(cause.launchId);
        if (found) setLocal(found);
      }
    } finally {
      setBusy(false);
    }
  };

  const acknowledge = async () => {
    if (!launch || busy) return;
    setBusy(true);
    setError("");
    try {
      await acknowledgeLaunch(launch.id);
      const found = await fetchLaunch(launch.id);
      setLocal(found ?? { ...launch, status: "exited", error: undefined });
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setBusy(false);
    }
  };

  const title = session?.title || bare?.cwd || "终端";
  const agent = session?.agent ?? bare?.agent ?? "";
  const cwd = session?.cwd || bare?.cwd || "";

  return (
    <aside
      className="session-panel"
      role="complementary"
      aria-label="会话面板"
      data-testid="session-panel"
    >
      <header className="panel-head">
        <div className="panel-identity">
          <div className="panel-title-row">
            {agent && (
              <span className={`agent-badge ${agent}`}>{agentName(agent)}</span>
            )}
            <h2 data-testid="panel-title" title={title}>
              {title}
            </h2>
          </div>
          <p title={session ? `${cwd} · ${session.id}` : cwd}>
            <code data-testid="panel-cwd">{cwd || "—"}</code>
            {session && (
              <>
                {" · "}
                <code data-testid="panel-session-id">{session.id}</code>
              </>
            )}
          </p>
        </div>
        <button
          type="button"
          className="panel-close"
          data-testid="panel-close"
          aria-label="关闭会话面板"
          onClick={onClose}
        >
          <X size={16} aria-hidden />
          关闭
        </button>
      </header>

      <div className="panel-tabs" role="tablist" aria-label="会话内容">
        <button
          type="button"
          role="tab"
          id="panel-tab-terminal"
          aria-selected={tab === "terminal"}
          aria-controls="panel-terminal"
          data-testid="panel-tab-terminal"
          onClick={() => setTab("terminal")}
        >
          终端
        </button>
        {session && (
          <button
            type="button"
            role="tab"
            id="panel-tab-chat"
            aria-selected={tab === "chat"}
            aria-controls="panel-chat"
            data-testid="panel-tab-chat"
            onClick={() => {
              setChatMounted(true);
              setTab("chat");
            }}
          >
            对话
          </button>
        )}
        {session && (
          <button
            type="button"
            role="tab"
            id="panel-tab-history"
            aria-selected={tab === "history"}
            aria-controls="panel-history"
            data-testid="panel-tab-history"
            onClick={() => setTab("history")}
          >
            历史
          </button>
        )}
      </div>

      {session && chatMounted && (
        <div
          className={tab === "chat" ? "panel-chat" : "panel-chat hidden"}
          id="panel-chat"
          role="tabpanel"
          aria-labelledby="panel-tab-chat"
          data-testid="panel-chat"
        >
          <ChatView
            session={session}
            launch={launch}
            activity={launch?.activity}
            onSwitchToTerminal={() => setTab("terminal")}
          />
        </div>
      )}

      {tab === "history" && session ? (
        <div
          className="panel-history"
          id="panel-history"
          role="tabpanel"
          aria-labelledby="panel-tab-history"
        >
          <HistoryView session={session} />
        </div>
      ) : (
        // The terminal pane stays mounted while another tab is shown, so
        // switching to 对话 never drops the PTY socket or the replay buffer.
        <div
          className={tab === "terminal" ? "panel-terminal" : "panel-terminal hidden"}
          id="panel-terminal"
          role="tabpanel"
          aria-labelledby="panel-tab-terminal"
          data-testid="panel-terminal"
        >
          {remote && session ? (
            <RemoteSession key={session.key} session={session} admin={admin} />
          ) : launch && active ? (
            // The key remounts the view once an opening launch reports running,
            // so a socket attempted before the worker published its endpoint is
            // retried instead of staying failed on the same launch id.
            <LiveTerminal
              key={`${launch.id}-${running ? "running" : "opening"}`}
              launchId={launch.id}
            />
          ) : (
            <div className="panel-launch" data-testid="panel-launch">
              <h3>继续这个会话</h3>
              <p className="panel-hint" data-testid="panel-hint">
                终端在网页中运行，不会弹出原生窗口；关闭面板不会结束终端进程。
              </p>
              <p
                className={`launch-status ${launch?.status ?? ""}`}
                role="status"
                data-testid="panel-launch-status"
              >
                {launch
                  ? launchStatusLabels[launch.status] +
                    (launch.status === "failed" && launch.error
                      ? `：${launch.error}`
                      : "")
                  : "尚未在此会话中启动终端"}
              </p>
              {unknown && (
                <p className="launch-hint" data-testid="panel-unknown-hint">
                  只在确认原终端进程已经退出后才解除；解除不会结束任何进程。
                </p>
              )}
              {session && (
                <button
                  type="button"
                  className="primary"
                  data-testid="panel-open-session"
                  disabled={!canOpen}
                  onClick={() => void open()}
                >
                  <Play size={15} aria-hidden />
                  {busy ? "正在启动…" : "在网页终端中继续"}
                </button>
              )}
              {unknown && (
                <button
                  type="button"
                  className="acknowledge"
                  data-testid="panel-acknowledge"
                  disabled={busy}
                  onClick={() => void acknowledge()}
                >
                  <ShieldCheck size={14} aria-hidden />
                  确认原终端已关闭并解除
                </button>
              )}
              {launch && !session && (
                <p className="panel-hint">
                  这是新建会话的启动记录；Agent
                  写入第一条原生记录后，刷新目录即可在左侧会话列表中继续查看。
                </p>
              )}
              {error && (
                <p
                  className="banner error"
                  role="alert"
                  data-testid="panel-error"
                >
                  {error}
                </p>
              )}
            </div>
          )}
        </div>
      )}
    </aside>
  );
}
