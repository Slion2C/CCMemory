import HubWorkspace from "./HubWorkspace";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  ChevronDown,
  EyeOff,
  GitBranch,
  List,
  SquareTerminal,
  PanelLeft,
  Star,
  MessagesSquare,
} from "lucide-react";
import LocalWorktrees from "./LocalWorktrees";
import { WorkbenchTopbar } from "./DesignChrome";
import HubLauncherDialog, {
  emptyHubStatus,
  type HubLaunchStatus,
} from "./HubLauncherDialog";
import {
  agentName,
  api,
  ApiError,
  setUnauthorizedHandler,
  checkStreamAuthentication,
  type AuthStatus,
  type Launch,
  type Session,
  type RepositorySummary,
} from "./api";
import {
  afterAuthLoss,
  displayedSession,
  invalidateSessionRequests,
  isAbortError,
  sessionCurrent,
  sessionEpoch,
  sessionSignal,
} from "./authView";
import LoginDialog from "./LoginDialog";
import {
  isActiveLaunch,
  launchStatusLabels,
  useAgents,
  useStatusLaunches,
} from "./launches";
import MetadataBanner from "./MetadataBanner";
import NewSessionDialog from "./NewSessionDialog";
import SearchBox from "./SearchBox";
import SessionList, { projectName } from "./SessionList";
import SessionPanel from "./SessionPanel";
import Warnings from "./Warnings";

import { notifyResource, useLiveRefresh, type Resource } from "./liveRefresh";

type View = "visible" | "hidden" | "favorites";

type SessionResponse = {
  sessions: Session[];
  repositories?: RepositorySummary[];
  metadataError?: string;
};

function sessionsPath(query: string): string {
  return query ? `/sessions?q=${encodeURIComponent(query)}` : "/sessions";
}

export default function App() {
  const [sessions, setSessions] = useState<Session[]>([]);
  const [repositories, setRepositories] = useState<RepositorySummary[]>([]);
  const [warnings, setWarnings] = useState<string[]>([]);
  const [dismissedWarnings, setDismissedWarnings] = useState("");
  const [error, setError] = useState("");
  const [metadataError, setMetadataError] = useState("");
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [project, setProject] = useState("all");
  const [selectedKey, setSelectedKey] = useState("");
  const [view, setView] = useState<View>("visible");
  const [newOpen, setNewOpen] = useState(false);
  // The worktree panel can prefill the new-session dialog with its directory.
  const [newSessionCwd, setNewSessionCwd] = useState<string | undefined>(undefined);
  const [sidebarCollapsed, setSidebarCollapsed] = useState(false);
  const [mobileOpen, setMobileOpen] = useState(false);
  const [lane, setLane] = useState<"worktrees" | "sessions">("sessions");
  const [hubStatus, setHubStatus] = useState<HubLaunchStatus>(emptyHubStatus);
  const [hubLauncherOpen, setHubLauncherOpen] = useState(false);
  const [isMobile, setIsMobile] = useState(
    () => window.matchMedia("(max-width: 760px)").matches,
  );
  const [selectedSession, setSelectedSession] = useState<Session>();
  const [panelTab, setPanelTab] = useState<"terminal" | "chat" | "history">(
    "terminal",
  );
  const sidebarRef = useRef<HTMLElement>(null);
  const navToggleRef = useRef<HTMLButtonElement>(null);
  const restoreNavFocusRef = useRef(false);
  // panelLaunch keeps a launch that has no catalog row yet (a new session) or
  // that the user re-opened from the recent-launch list. The right-hand panel
  // shows that launch's terminal instead of a session's history.
  const [panelLaunch, setPanelLaunch] = useState<Launch>();
  // appliedQuery is the query the server last matched; the periodic refresh and
  // the manual refresh both keep it so a search survives a rescan.
  const [appliedQuery, setAppliedQuery] = useState("");
  const [auth, setAuth] = useState<AuthStatus | null>(null);
  const queryRef = useRef("");
  // Only the newest request may update the list: a slow response from an
  // earlier query must not overwrite a newer search result.
  const requestRef = useRef(0);
  // Logout and 401 share this. It drops the previous identity before the next
  // paint and aborts requests that would otherwise restore that session.
  const forgetRef = useRef<() => void>(() => {});
  const dropHeldSession = () => {
    const cleared = afterAuthLoss({
      sessions,
      selectedKey,
      selectedSession,
      panelLaunch,
      appliedQuery,
    });
    setSessions(cleared.sessions);
    setRepositories([]);
    setSelectedKey(cleared.selectedKey);
    setSelectedSession(cleared.selectedSession);
    setPanelLaunch(cleared.panelLaunch);
    setAppliedQuery(cleared.appliedQuery);
    queryRef.current = "";
    setProject("all");
    setNewOpen(false);
    setMobileOpen(false);
    setMetadataError("");
    setError("");
    setWarnings([]);
    setDismissedWarnings("");
    setBusy(false);
  };
  forgetRef.current = () => {
    invalidateSessionRequests();
    requestRef.current += 1;
    dropHeldSession();
    setLoading(false);
    setAuth({
      mode: "hub",
      authenticated: false,
      admin: false,
      allowedRepos: [],
    });
  };

  const load = useCallback(async (scan: boolean) => {
    const request = ++requestRef.current;
    const epoch = sessionEpoch();
    const stale = () =>
      request !== requestRef.current || !sessionCurrent(epoch);
    try {
      if (scan) {
        const result = await api<{ warnings: string[] }>("/refresh", "POST");
        // Warnings describe the completed scan, not the list read below. A
        // newer list request superseding this one must not hide them.
        if (!sessionCurrent(epoch)) return;
        setWarnings(result.warnings);
      }
      const result = await api<SessionResponse>(sessionsPath(queryRef.current));
      if (stale()) return;
      setSessions(result.sessions);
      setRepositories(result.repositories ?? []);
      if (!queryRef.current)
        setSelectedSession((previous) =>
          previous
            ? result.sessions.find((item) => item.key === previous.key)
            : undefined,
        );
      setMetadataError(result.metadataError ?? "");
      setError("");
    } catch (cause) {
      if (
        stale() ||
        isAbortError(cause) ||
        (cause instanceof ApiError && cause.status === 0)
      ) {
        return;
      }
      if (cause instanceof ApiError && cause.status === 401) {
        forgetRef.current();
        return;
      }
      setError("无法连接本地服务：" + String(cause));
    } finally {
      if (!stale()) setLoading(false);
    }
  }, []);

  useEffect(() => {
    setUnauthorizedHandler(() => {
      forgetRef.current();
    });
    return () => setUnauthorizedHandler(null);
  }, []);

  useEffect(() => {
    let cancelled = false;
    const epoch = sessionEpoch();
    api<AuthStatus>("/auth/status")
      .then((status) => {
        if (!cancelled && sessionCurrent(epoch)) setAuth(status);
      })
      .catch((cause) => {
        if (cancelled || isAbortError(cause)) return;
        if (
          cause instanceof ApiError &&
          (cause.status === 0 || cause.status === 401)
        )
          return;
        setError("无法确认登录状态：" + String(cause));
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const sessionReady =
    auth !== null && (auth.mode === "local" || auth.authenticated);

  // The Hub launcher only exists in Local mode; poll lightly so a crash or an
  // external stop updates the topbar without a second status channel.
  useEffect(() => {
    if (!sessionReady || auth?.mode !== "local") return;
    let cancelled = false;
    const load = () => {
      void api<HubLaunchStatus>("/hub-launcher")
        .then((status) => {
          if (!cancelled) setHubStatus(status);
        })
        .catch(() => {
          /* The dialog reports failures; the topbar keeps its last state. */
        });
    };
    load();
    const timer = window.setInterval(load, 10000);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [sessionReady, auth?.mode]);

  const reloadDirectory = useCallback(() => load(false), [load]);
  useLiveRefresh(
    reloadDirectory,
    "directory devices history",
    sessionReady && auth?.mode === "local",
  );
  const refreshHistory = useCallback(() => {
    window.dispatchEvent(new Event("agentrepo-history-event"));
  }, []);
  useLiveRefresh(
    refreshHistory,
    "history",
    sessionReady && auth?.mode === "local",
  );

  // Native EventSource hides 401 and retries forever. Close on error and confirm
  // authentication before reconnecting; epoch invalidation closes old streams now.
  useEffect(() => {
    if (!auth || !sessionReady) return;
    let disposed = false;
    let events: EventSource | undefined;
    let retry: number | undefined;
    // A reconnect means this page may have missed events; it must re-read every
    // resource once. The first successful connection is not a reconnect: the
    // initial load already fetched the same data, so broadcasting "all" here
    // would issue a duplicate first-screen round of every endpoint.
    let wasDisconnected = false;
    const epoch = sessionEpoch();
    const signal = sessionSignal();
    const current = () => !disposed && sessionCurrent(epoch) && !signal.aborted;
    const disconnect = () => {
      window.clearTimeout(retry);
      retry = undefined;
      events?.close();
      events = undefined;
    };
    const connect = () => {
      disconnect();
      if (!current() || document.hidden) {
        // While hidden the stream is closed. Treat the next open as a reconnect
        // so a page that was away catches up once it becomes visible again.
        wasDisconnected = true;
        return;
      }
      const stream = new EventSource("/api/events");
      events = stream;
      const active = () => current() && events === stream;
      stream.addEventListener("open", () => {
        if (!active()) return;
        if (wasDisconnected) {
          wasDisconnected = false;
          notifyResource("all");
        }
      });
      stream.addEventListener("history", () => {
        if (active()) notifyResource("history");
      });
      stream.addEventListener("change", (event) => {
        if (!active()) return;
        try {
          const resource = (
            JSON.parse((event as MessageEvent<string>).data) as {
              resource: Resource;
            }
          ).resource;
          if (
            ["directory", "devices", "executions", "launches"].includes(
              resource,
            )
          )
            notifyResource(resource);
        } catch {
          /* malformed hints carry no authority */
        }
      });
      stream.onerror = () => {
        if (!active()) return;
        wasDisconnected = true;
        disconnect();
        void checkStreamAuthentication()
          .then((valid) => {
            if (valid && current() && !events)
              retry = window.setTimeout(connect, 1500);
          })
          .catch(() => {
            // A network failure is not a logout, but native blind retry stays off.
            if (current() && !events) retry = window.setTimeout(connect, 3000);
          });
      };
    };
    signal.addEventListener("abort", disconnect, { once: true });
    document.addEventListener("visibilitychange", connect);
    connect();
    return () => {
      disposed = true;
      signal.removeEventListener("abort", disconnect);
      document.removeEventListener("visibilitychange", connect);
      disconnect();
    };
  }, [auth, sessionReady]);

  // The search box debounces; only a settled query is fetched. The guard keeps
  // the initial empty value from triggering a second load on mount.
  useEffect(() => {
    if (!sessionReady || auth?.mode === "hub") return;
    if (appliedQuery === queryRef.current) return;
    queryRef.current = appliedQuery;
    void load(false);
  }, [appliedQuery, load, sessionReady, auth?.mode]);

  const hiddenCount = useMemo(
    () => sessions.filter((session) => session.hidden).length,
    [sessions],
  );

  // The API returns every session; the visible/hidden views only filter the
  // display, so a hidden session can always be restored from the hidden view.
  const scoped = useMemo(
    () =>
      sessions.filter((session) =>
        view === "hidden"
          ? session.hidden
          : view === "favorites"
            ? session.favorite && !session.hidden
            : !session.hidden,
      ),
    [sessions, view],
  );

  const projects = useMemo(() => {
    const counts = new Map<string, number>();
    for (const session of scoped) {
      const name = session.repoKey || session.project || "未知工作目录";
      counts.set(name, (counts.get(name) ?? 0) + 1);
    }
    return [...counts.entries()].sort(([a], [b]) => a.localeCompare(b));
  }, [scoped]);

  // Directory suggestions for the new-session form: every native working
  // path already in the catalog, independent of the current view or search.
  const projectPaths = useMemo(
    () =>
      [...new Set(sessions.map((session) => session.cwd).filter(Boolean))].sort(
        (a, b) => a.localeCompare(b),
      ),
    [sessions],
  );

  // The single /api/status poll loop: session cards resolve their launch by key,
  // the panel also matches new-session launches, and a bare launch polls by ID.
  const launches = useStatusLaunches(sessionReady && auth?.mode === "local");
  const agents = useAgents(false);

  const logout = async () => {
    // Drop in-flight catalog reads before the POST, so a slow search cannot
    // repaint the previous session after this identity is gone. The view stays
    // until the server accepts the logout; a failed POST may still hold the cookie.
    invalidateSessionRequests();
    requestRef.current += 1;
    try {
      await api("/auth/logout", "POST");
    } catch (cause) {
      if (
        isAbortError(cause) ||
        (cause instanceof ApiError &&
          (cause.status === 0 || cause.status === 401))
      ) {
        return;
      }
      setLoading(false);
      // Logout invalidated the old stream epoch before the POST. If logout was
      // rejected, resume only the still-held identity in a fresh stream effect.
      setAuth((previous) =>
        previous && (previous.mode === "local" || previous.authenticated)
          ? { ...previous }
          : previous,
      );
      setError(cause instanceof Error ? cause.message : "无法退出登录");
      return;
    }
    forgetRef.current();
  };
  const recentLaunches = useMemo(
    () => launches.filter(isActiveLaunch).slice(-5).reverse(),
    [launches],
  );

  // A search can drop the selected project from the sidebar. Fall back to all
  // projects instead of showing an empty list for a project that no longer has
  // a matching session.
  const activeProject =
    project === "all" || projects.some(([path]) => path === project)
      ? project
      : "all";

  // Friendly project labels: repository or directory basename, with the parent
  // segment appended only when two projects would otherwise read the same.
  const projectFilterOptions = useMemo(() => {
    const entries = projects.map(([path, count]) => {
      const repository = repositories.find((repo) => repo.repoKey === path);
      const sample = sessions.find(
        (session) => (session.repoKey || session.project) === path,
      );
      const cwd = sample?.cwd || sample?.project || "";
      const source = path.startsWith("git:") ? path.slice(4) : cwd || path;
      const segments = source.split(/[\\/]/).filter(Boolean);
      const label =
        repository?.name?.trim() ||
        segments.at(-1) ||
        projectName(path) ||
        path;
      return {
        value: path,
        label,
        hint: cwd || path,
        count,
        parent: segments.at(-2) ?? "",
      };
    });
    const labelCounts = new Map<string, number>();
    for (const entry of entries)
      labelCounts.set(entry.label, (labelCounts.get(entry.label) ?? 0) + 1);
    const options = entries.map(({ parent, ...entry }) => ({
      ...entry,
      label:
        (labelCounts.get(entry.label) ?? 0) > 1 && parent
          ? `${entry.label} · ${parent}`
          : entry.label,
    }));
    return [
      {
        value: "all",
        label: "全部项目",
        hint: "显示所有项目",
        count: sessions.length - hiddenCount,
      },
      ...options,
    ];
  }, [projects, repositories, sessions, hiddenCount]);

  const visible = useMemo(
    () =>
      activeProject === "all"
        ? scoped
        : scoped.filter(
            (session) =>
              (session.repoKey || session.project || "未知工作目录") ===
              activeProject,
          ),
    [scoped, activeProject],
  );

  // A query may match only hidden sessions while the visible view is showing.
  // Count them so the empty state can offer the explicit next step instead of
  // silently dropping the match.
  const hiddenMatches = useMemo(
    () =>
      view === "visible"
        ? sessions.filter((session) => session.hidden).length
        : 0,
    [sessions, view],
  );

  // The panel follows the live catalog entry so a refresh that lists a newer
  // size keeps the same session open. While a search is active, load leaves
  // selectedSession in place, so a signed-out identity must clear it or the
  // next login still shows the previous title, path and native id.
  const panelSession = displayedSession({
    sessionReady,
    sessions,
    selectedKey,
    selectedSession,
  });
  const panelOpen = sessionReady && Boolean(panelSession || panelLaunch);

  const refresh = async () => {
    setBusy(true);
    try {
      await load(true);
    } finally {
      setBusy(false);
    }
  };

  const selectView = (next: View) => {
    setView(next);
    setProject("all");
  };

  // Selecting a session opens the panel on its terminal tab. Clicking a card
  // never starts a native window; the launch only appears after an explicit
  // 「在网页终端中继续」.
  const selectSession = useCallback((session: Session) => {
    setPanelLaunch(undefined);
    setSelectedKey(session.key);
    setSelectedSession(session);
    setPanelTab("terminal");
    setMobileOpen(false);
  }, []);

  const viewSessionHistory = useCallback((session: Session) => {
    setPanelLaunch(undefined);
    setSelectedKey(session.key);
    setSelectedSession(session);
    setPanelTab("history");
    setMobileOpen(false);
  }, []);

  const viewLaunchTerminal = useCallback((launch: Launch) => {
    setSelectedKey("");
    setSelectedSession(undefined);
    setPanelLaunch(launch);
    setPanelTab("terminal");
    setMobileOpen(false);
  }, []);

  const closePanel = useCallback(() => {
    setSelectedKey("");
    setSelectedSession(undefined);
    setPanelLaunch(undefined);
  }, []);

  const handleSaved = useCallback((updated: Session) => {
    setSelectedSession((previous) =>
      previous?.key === updated.key ? updated : previous,
    );
    setSessions((previous) =>
      previous.map((session) =>
        session.key === updated.key ? updated : session,
      ),
    );
  }, []);

  // The small-screen navigation is a drawer. Keep keyboard focus inside it,
  // return focus to its opener, and let xterm own Escape outside the drawer.
  useEffect(() => {
    if (!mobileOpen) {
      // The main element must lose `inert` before its toggle can receive focus.
      if (restoreNavFocusRef.current) {
        restoreNavFocusRef.current = false;
        navToggleRef.current?.focus();
      }
      return;
    }
    const first =
      sidebarRef.current?.querySelector<HTMLButtonElement>("button");
    first?.focus();
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        // Let nested sidebar disclosures close before dismissing the drawer.
        if (
          event.target instanceof HTMLElement &&
          event.target.closest(
            ".project-details, .project-menu[open], .project-filter-menu[open], .sidebar-help[open]",
          )
        )
          return;
        event.preventDefault();
        event.stopImmediatePropagation();
        restoreNavFocusRef.current = true;
        setMobileOpen(false);
      }
      if (event.key === "Tab") {
        const focusable = [
          ...(sidebarRef.current?.querySelectorAll<HTMLElement>(
            'button:not(:disabled), input, select, summary, [tabindex="0"]',
          ) ?? []),
        ].filter((el) => {
          // A closed <details> can still lay its children out in modern Chrome
          // (content-visibility), so getClientRects alone would let the focus trap
          // land on an invisible button instead of the visible summary.
          if (typeof el.checkVisibility === "function") {
            return el.checkVisibility({
              checkOpacity: true,
              checkVisibilityCSS: true,
            });
          }
          return el.getClientRects().length > 0;
        });
        const first = focusable[0],
          last = focusable.at(-1);
        if (event.shiftKey && document.activeElement === first) {
          event.preventDefault();
          last?.focus();
        } else if (!event.shiftKey && document.activeElement === last) {
          event.preventDefault();
          first?.focus();
        }
      }
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [mobileOpen]);

  useEffect(() => {
    const media = window.matchMedia("(max-width: 760px)");
    const changed = () => {
      setIsMobile(media.matches);
      setMobileOpen(false);
    };
    media.addEventListener("change", changed);
    return () => media.removeEventListener("change", changed);
  }, []);

  const showNew = () => {
    setMobileOpen(false);
    setNewSessionCwd(undefined);
    setNewOpen(true);
  };
  // A new session started from the worktree panel opens the same dialog with
  // that directory prefilled; it is still the ordinary /api/new path.
  const showNewIn = useCallback((cwd: string) => {
    setMobileOpen(false);
    setNewSessionCwd(cwd);
    setNewOpen(true);
  }, []);
  const toggleSidebar = () => {
    if (window.matchMedia("(max-width: 760px)").matches)
      setMobileOpen((open) => !open);
    else setSidebarCollapsed((collapsed) => !collapsed);
  };

  if (auth?.mode === "hub" && !auth.authenticated) {
    return (
      <div className="app login-app">
        <LoginDialog
          onLoggedIn={(status) => {
            dropHeldSession();
            setLoading(true);
            setAuth(status);
          }}
        />
      </div>
    );
  }

  if (auth?.mode === "hub" && auth.authenticated)
    return (
      <HubWorkspace
        admin={Boolean(auth.admin)}
        onLogout={() => void logout()}
      />
    );

  return (
    <div
      className={`app${sidebarCollapsed ? " sidebar-collapsed" : ""}${mobileOpen ? " sidebar-open" : ""}`}
    >
      <div className="app-frame" inert={newOpen || hubLauncherOpen}>
        <WorkbenchTopbar
          projectValue={activeProject}
          projectOptions={projectFilterOptions}
          onProjectChange={setProject}
          host={window.location.host || "127.0.0.1"}
          busy={busy}
          navExpanded={isMobile ? mobileOpen : !sidebarCollapsed}
          navToggleRef={navToggleRef}
          onToggleNav={toggleSidebar}
          onRefresh={() => void refresh()}
          onNew={showNew}
          hubState={hubStatus.state}
          onOpenHubLauncher={() => setHubLauncherOpen(true)}
        />
        {mobileOpen && (
          <button
            className="sidebar-backdrop"
            aria-label="关闭会话导航"
            onClick={() => {
              restoreNavFocusRef.current = true;
              setMobileOpen(false);
            }}
          />
        )}
        <aside className="sidebar" aria-label="会话导航" ref={sidebarRef}>
          <header className="lane-head">
            <button
              type="button"
              className="icon-button lane-collapse"
              aria-label="收起会话导航"
              onClick={() => {
                restoreNavFocusRef.current = isMobile;
                setMobileOpen(false);
                if (!isMobile) setSidebarCollapsed(true);
                if (!isMobile) navToggleRef.current?.focus();
              }}
            >
              <PanelLeft size={16} aria-hidden />
            </button>
            <div className="lane-switch" role="group" aria-label="左侧视图">
              <button
                type="button"
                aria-pressed={lane === "worktrees"}
                className={lane === "worktrees" ? "selected" : ""}
                onClick={() => setLane("worktrees")}
              >
                <GitBranch size={14} aria-hidden />
                工作树
              </button>
              <button
                type="button"
                aria-pressed={lane === "sessions"}
                className={lane === "sessions" ? "selected" : ""}
                onClick={() => setLane("sessions")}
              >
                <List size={14} aria-hidden />
                会话列表
              </button>
            </div>
          </header>
          <div className="lane-catalog" hidden={lane !== "sessions"}>
            <SearchBox onSearch={setAppliedQuery} />
            <nav className="view-nav" aria-label="会话范围">
              <button
                type="button"
                aria-label="全部会话"
                aria-pressed={view === "visible"}
                className={view === "visible" ? "selected" : ""}
                onClick={() => selectView("visible")}
              >
                <MessagesSquare size={14} aria-hidden />
                <span>全部</span>
                <small>{sessions.length - hiddenCount}</small>
              </button>
              <button
                type="button"
                aria-label="收藏会话列表"
                aria-pressed={view === "favorites"}
                className={view === "favorites" ? "selected" : ""}
                onClick={() => selectView("favorites")}
              >
                <Star size={14} aria-hidden />
                <span>收藏</span>
                <small>
                  {sessions.filter((s) => s.favorite && !s.hidden).length}
                </small>
              </button>
              <button
                type="button"
                aria-pressed={view === "hidden"}
                className={view === "hidden" ? "selected" : ""}
                data-testid="hidden-nav"
                onClick={() => selectView("hidden")}
              >
                <EyeOff size={14} aria-hidden />
                <span>已隐藏</span>
                <small>{hiddenCount}</small>
              </button>
            </nav>
            <div className="sidebar-list-head">
              <span>
                {view === "hidden"
                  ? "已隐藏的会话"
                  : view === "favorites"
                    ? "收藏的会话"
                    : "项目与会话"}
              </span>
              <ProjectFilter
                options={projectFilterOptions}
                value={activeProject}
                onChange={setProject}
              />
            </div>
            <div className="sidebar-scroll">
              {loading || !sessionReady ? (
                <p className="loading">
                  {auth === null ? "正在确认登录状态…" : "正在读取本机会话…"}
                </p>
              ) : (
                <SessionList
                  sessions={visible}
                  repositories={repositories}
                  query={appliedQuery}
                  hiddenMatches={hiddenMatches}
                  selectedKey={selectedKey}
                  onSelect={selectSession}
                  onViewHistory={viewSessionHistory}
                  launches={launches}
                  onViewTerminal={selectSession}
                  hiddenView={view === "hidden"}
                  favoritesView={view === "favorites"}
                  onShowHidden={() => selectView("hidden")}
                  onSaved={handleSaved}
                  onError={setError}
                />
              )}
              <section
                className="recent-launches"
                aria-label="最近的终端启动"
                data-testid="recent-launches"
              >
                {recentLaunches.length > 0 && (
                  <>
                    <h2 className="recent-heading">终端记录</h2>
                    {recentLaunches.map((launch) => (
                      <div
                        className="launch-item"
                        data-testid="launch-item"
                        key={launch.id}
                      >
                        <SquareTerminal size={15} aria-hidden />
                        <button
                          type="button"
                          className="launch-terminal-link"
                          data-testid="launch-terminal"
                          aria-label={`在面板中查看终端：${launch.cwd}`}
                          title={launch.cwd}
                          onClick={() => viewLaunchTerminal(launch)}
                        >
                          <span>{projectName(launch.cwd)}</span>
                          <small>{agentName(launch.agent)}</small>
                        </button>
                        <span
                          className={`launch-status ${launch.status}`}
                          data-testid="launch-item-status"
                        >
                          {launchStatusLabels[launch.status]}
                        </span>
                      </div>
                    ))}
                  </>
                )}
              </section>
            </div>
          </div>
          {lane === "worktrees" && (
            <LocalWorktrees
              repositories={repositories}
              project={activeProject}
              selectedCwd={panelSession?.cwd}
              onNewSession={showNewIn}
            />
          )}
          <footer className="sidebar-foot" hidden={lane === "worktrees"}>
            <div className="sidebar-status">
              <span className="local-indicator" aria-hidden />
              <span>本机服务</span>
              <span className="sidebar-readonly">原生记录只读</span>
            </div>
            <details
              className="sidebar-help"
              onKeyDown={(event) => {
                if (event.key === "Escape") {
                  event.preventDefault();
                  event.stopPropagation();
                  event.currentTarget.open = false;
                  event.currentTarget.querySelector("summary")?.focus();
                }
              }}
            >
              <summary>使用与安全说明</summary>
              <div className="sidebar-help-body">
                <strong>使用与安全说明</strong>
                <p data-testid="grouping-note">
                  仓库按规范化 Git
                  远程身份归并，各设备保留自己的本机原生工作路径，
                  不代表跨设备共享路径。无远程或非 Git
                  目录标为“仅限本机”。目录在变更事件后更新，页面可见时最多约 60
                  秒再读一次。手动刷新会重新扫描本机目录，和这次自动更新不是同一步。搜索覆盖标题、工作路径与原生
                  ID。
                </p>
                <p data-testid="terminal-scope-note">
                  仅管理由 AgentRepo 启动的终端；在 AgentRepo
                  之外启动的终端不在互斥保护范围内。终端默认在网页中运行，不会弹出原生窗口。
                </p>
                <p data-testid="loopback-note">
                  服务只监听本机回环地址（127.0.0.1），无认证、单用户；请勿通过反向代理或其他方式暴露到网络。
                </p>
                <button
                  type="button"
                  className="text-button"
                  onClick={(event) => {
                    const help = event.currentTarget.closest("details");
                    if (help) {
                      help.open = false;
                      help.querySelector("summary")?.focus();
                    }
                  }}
                >
                  收起说明
                </button>
              </div>
            </details>
          </footer>
        </aside>
        <main className="main" inert={mobileOpen}>
          <MetadataBanner message={metadataError} />
          {error && (
            <div className="banner error" role="alert">
              {error}
            </div>
          )}
          {warnings.length > 0 && warnings.join("\n") !== dismissedWarnings && (
            <Warnings
              warnings={warnings}
              onDismiss={() => setDismissedWarnings(warnings.join("\n"))}
            />
          )}
          {panelOpen ? (
            <SessionPanel
              session={panelSession}
              launch={panelLaunch}
              launches={launches}
              initialTab={panelTab}
              onClose={closePanel}
            />
          ) : (
            <section className="workspace-welcome" aria-label="工作区入口">
              <h1>选择一个会话</h1>
              <p>
                从左侧会话列表打开已有会话，或新建一个会话。
                终端在网页中运行，关闭面板不会结束终端进程。
              </p>
              <button className="primary" type="button" onClick={showNew}>
                新建会话
              </button>
            </section>
          )}
        </main>
      </div>
      {newOpen && (
        <NewSessionDialog
          projects={projectPaths}
          agents={agents}
          repositories={repositories}
          initialCwd={newSessionCwd}
          onClose={() => setNewOpen(false)}
          onViewTerminal={(launch) => {
            setNewOpen(false);
            viewLaunchTerminal(launch);
          }}
        />
      )}
      {hubLauncherOpen && (
        <HubLauncherDialog
          status={hubStatus}
          onChanged={setHubStatus}
          onClose={() => setHubLauncherOpen(false)}
        />
      )}
    </div>
  );
}

type ProjectFilterOption = {
  value: string;
  label: string;
  hint: string;
  count: number;
};

/** Dark, keyboard-operable project filter: native select popups follow the OS
 * theme on Windows, so the list is rendered in-page instead. */
function ProjectFilter({
  options,
  value,
  onChange,
}: {
  options: ProjectFilterOption[];
  value: string;
  onChange: (value: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const selected = options.find((option) => option.value === value);
  const close = (restoreFocus = false) => {
    setOpen(false);
    if (restoreFocus) triggerRef.current?.focus();
  };
  useEffect(() => {
    if (!open) return;
    const closeOutside = (event: MouseEvent) => {
      if (!ref.current?.contains(event.target as Node)) setOpen(false);
    };
    document.addEventListener("mousedown", closeOutside);
    return () => document.removeEventListener("mousedown", closeOutside);
  }, [open]);
  const choose = (next: string) => {
    onChange(next);
    close(true);
  };
  const moveFocus = (step: number) => {
    const elements = [
      ...(ref.current?.querySelectorAll<HTMLButtonElement>(
        '.project-filter-popover [role="option"]',
      ) ?? []),
    ];
    if (elements.length === 0) return;
    const current = elements.indexOf(
      document.activeElement as HTMLButtonElement,
    );
    const next = elements[(current + step + elements.length) % elements.length];
    next?.focus();
  };
  return (
    <div
      className="project-filter-menu"
      ref={ref}
      onKeyDown={(event) => {
        if (event.key === "Escape") {
          event.preventDefault();
          event.stopPropagation();
          close(true);
          return;
        }
        if (open && (event.key === "ArrowDown" || event.key === "ArrowUp")) {
          event.preventDefault();
          moveFocus(event.key === "ArrowDown" ? 1 : -1);
        }
      }}
      onBlur={(event) => {
        if (!event.currentTarget.contains(event.relatedTarget as Node | null)) {
          setOpen(false);
        }
      }}
    >
      <button
        type="button"
        className="project-filter"
        ref={triggerRef}
        aria-label="筛选项目"
        aria-haspopup="listbox"
        aria-expanded={open}
        title={selected?.hint}
        onClick={() => setOpen((current) => !current)}
      >
        <span>{selected?.label ?? "全部项目"}</span>
        <ChevronDown size={13} aria-hidden />
      </button>
      {open && (
        <div
          className="project-filter-popover"
          role="listbox"
          aria-label="项目筛选"
        >
          {options.map((option) => (
            <button
              key={option.value}
              type="button"
              role="option"
              aria-selected={option.value === value}
              title={option.hint}
              onClick={() => choose(option.value)}
            >
              <span>{option.label}</span>
              <small>{option.count}</small>
            </button>
          ))}
        </div>
      )}
    </div>
  );
}
