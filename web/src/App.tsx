import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { EyeOff, FolderGit2, Plus, RefreshCw, SquareTerminal } from "lucide-react";
import { agentName, api, type Launch, type Session } from "./api";
import { isActiveLaunch, launchStatusLabels, useStatusLaunches } from "./launches";
import MetadataBanner from "./MetadataBanner";
import NewSessionDialog from "./NewSessionDialog";
import SearchBox from "./SearchBox";
import SessionList from "./SessionList";
import SessionPanel from "./SessionPanel";
import Warnings from "./Warnings";

const REFRESH_INTERVAL_MS = 5000;

type View = "visible" | "hidden";

type SessionResponse = { sessions: Session[]; metadataError?: string };

function sessionsPath(query: string): string {
  return query ? `/sessions?q=${encodeURIComponent(query)}` : "/sessions";
}

export default function App() {
  const [sessions, setSessions] = useState<Session[]>([]);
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
  // panelLaunch keeps a launch that has no catalog row yet (a new session) or
  // that the user re-opened from the recent-launch list. The right-hand panel
  // shows that launch's terminal instead of a session's history.
  const [panelLaunch, setPanelLaunch] = useState<Launch>();
  // appliedQuery is the query the server last matched; the periodic refresh and
  // the manual refresh both keep it so a search survives a rescan.
  const [appliedQuery, setAppliedQuery] = useState("");
  const queryRef = useRef("");
  // Only the newest request may update the list: a slow response from an
  // earlier query must not overwrite a newer search result.
  const requestRef = useRef(0);

  const load = useCallback(async (scan: boolean) => {
    const request = ++requestRef.current;
    try {
      if (scan) {
        const result = await api<{ warnings: string[] }>("/refresh", "POST");
        if (request !== requestRef.current) return;
        setWarnings(result.warnings);
      }
      const result = await api<SessionResponse>(sessionsPath(queryRef.current));
      if (request !== requestRef.current) return;
      setSessions(result.sessions);
      setMetadataError(result.metadataError ?? "");
      setError("");
    } catch (cause) {
      if (request !== requestRef.current) return;
      setError("无法连接本地服务：" + String(cause));
    } finally {
      if (request === requestRef.current) setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load(true);
    const timer = window.setInterval(() => void load(true), REFRESH_INTERVAL_MS);
    return () => window.clearInterval(timer);
  }, [load]);

  // The search box debounces; only a settled query is fetched. The guard keeps
  // the initial empty value from triggering a second load on mount.
  useEffect(() => {
    if (appliedQuery === queryRef.current) return;
    queryRef.current = appliedQuery;
    void load(false);
  }, [appliedQuery, load]);

  const hiddenCount = useMemo(
    () => sessions.filter((session) => session.hidden).length,
    [sessions],
  );

  // The API returns every session; the visible/hidden views only filter the
  // display, so a hidden session can always be restored from the hidden view.
  const scoped = useMemo(
    () =>
      sessions.filter((session) =>
        view === "hidden" ? session.hidden : !session.hidden,
      ),
    [sessions, view],
  );

  const projects = useMemo(() => {
    const counts = new Map<string, number>();
    for (const session of scoped) {
      const name = session.project || "未知工作目录";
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
  const launches = useStatusLaunches();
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

  const visible = useMemo(
    () =>
      activeProject === "all"
        ? scoped
        : scoped.filter(
            (session) => (session.project || "未知工作目录") === activeProject,
          ),
    [scoped, activeProject],
  );

  // A query may match only hidden sessions while the visible view is showing.
  // Count them so the empty state can offer the explicit next step instead of
  // silently dropping the match.
  const hiddenMatches = useMemo(
    () => (view === "visible" ? sessions.filter((session) => session.hidden).length : 0),
    [sessions, view],
  );

  // The panel follows the live catalog entry so a refresh that lists a newer
  // size keeps the same session open; a removed session closes it.
  const panelSession = sessions.find((session) => session.key === selectedKey);
  const panelOpen = Boolean(panelSession || panelLaunch);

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
  }, []);

  const viewLaunchTerminal = useCallback((launch: Launch) => {
    setSelectedKey("");
    setPanelLaunch(launch);
  }, []);

  const closePanel = useCallback(() => {
    setSelectedKey("");
    setPanelLaunch(undefined);
  }, []);

  const handleSaved = useCallback((updated: Session) => {
    setSessions((previous) =>
      previous.map((session) =>
        session.key === updated.key ? updated : session,
      ),
    );
  }, []);

  return (
    <div className={`app${panelOpen ? " with-panel" : ""}`}>
      <aside className="sidebar" aria-label="项目导航">
        <div className="brand">
          <FolderGit2 size={20} aria-hidden />
          <div>
            <strong>AgentRepo</strong>
            <span>本地会话</span>
          </div>
        </div>

        <nav className="project-nav">
          <button
            aria-pressed={view === "visible" && activeProject === "all"}
            className={
              view === "visible" && activeProject === "all" ? "selected" : ""
            }
            onClick={() => selectView("visible")}
          >
            <span>全部会话</span>
            <small>{sessions.length - hiddenCount}</small>
          </button>
          <button
            aria-pressed={view === "hidden"}
            className={view === "hidden" ? "selected" : ""}
            data-testid="hidden-nav"
            onClick={() => selectView("hidden")}
          >
            <EyeOff size={15} aria-hidden />
            <span>已隐藏</span>
            <small>{hiddenCount}</small>
          </button>
          <p className="section-label">
            {view === "hidden" ? "隐藏会话的项目" : "项目目录"}
          </p>
          {projects.map(([path, count]) => (
            <button
              key={path}
              title={path}
              aria-pressed={activeProject === path}
              className={activeProject === path ? "selected" : ""}
              onClick={() => setProject(path)}
            >
              <FolderGit2 size={15} aria-hidden />
              <span className="nav-path">{path}</span>
              <small>{count}</small>
            </button>
          ))}
          {projects.length === 0 && (
            <p className="nav-hint">
              {view === "hidden" ? "没有隐藏的会话" : "尚未发现项目"}
            </p>
          )}
        </nav>

        <section
          className="recent-launches"
          aria-label="最近的终端启动"
          data-testid="recent-launches"
        >
          {recentLaunches.length > 0 && (
            <>
              <p className="section-label">最近的终端启动</p>
              {recentLaunches.map((launch) => (
                <div
                  className="launch-item"
                  data-testid="launch-item"
                  key={launch.id}
                >
                  <span className={`agent-badge ${launch.agent}`}>
                    {agentName(launch.agent)}
                  </span>
                  <span className="launch-item-cwd" title={launch.cwd}>
                    {launch.cwd}
                  </span>
                  <span
                    className={`launch-status ${launch.status}`}
                    data-testid="launch-item-status"
                  >
                    {launchStatusLabels[launch.status]}
                  </span>
                  <button
                    type="button"
                    data-testid="launch-terminal"
                    aria-label={`在面板中查看终端：${launch.cwd}`}
                    onClick={() => viewLaunchTerminal(launch)}
                  >
                    <SquareTerminal size={13} aria-hidden />
                    查看终端
                  </button>
                </div>
              ))}
            </>
          )}
        </section>

        <footer className="sidebar-foot">
          只读扫描原生记录，不修改任何会话文件。
          <br />
          <span data-testid="grouping-note">
            项目按本机原生工作路径分组，不代表跨设备仓库身份。
          </span>
        </footer>
      </aside>

      <main className="main">
        <header className="topbar">
          <div>
            <h1>{view === "hidden" ? "已隐藏的会话" : "本地会话"}</h1>
            <p>
              {view === "hidden"
                ? "隐藏的会话仍保留在原生目录中，恢复后回到项目列表。"
                : "按项目浏览本机 Codex 与 Claude Code 会话，可按标题、工作路径或原生 ID 搜索；可重命名、收藏或隐藏；显示名独立保存，不写入原生记录。"}
            </p>
          </div>
          <div className="topbar-actions">
            <SearchBox onSearch={setAppliedQuery} />
            <button
              className="primary"
              onClick={() => setNewOpen(true)}
              aria-label="新建会话"
              data-testid="new-session-open"
            >
              <Plus size={16} aria-hidden />
              新建会话
            </button>
            <button
              className="primary"
              disabled={busy}
              onClick={() => void refresh()}
              aria-label="刷新会话"
            >
              <RefreshCw size={16} aria-hidden />
              刷新
            </button>
          </div>
        </header>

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

        {loading ? (
          <p className="loading">正在读取本机会话…</p>
        ) : (
          <SessionList
            sessions={visible}
            query={appliedQuery}
            hiddenMatches={hiddenMatches}
            selectedKey={selectedKey}
            onSelect={selectSession}
            launches={launches}
            onViewTerminal={selectSession}
            hiddenView={view === "hidden"}
            onShowHidden={() => selectView("hidden")}
            onSaved={handleSaved}
            onError={setError}
          />
        )}

        <footer className="main-foot">
          每 5 秒刷新 · 搜索覆盖标题、工作路径与原生 ID，范围为当前视图 ·
          项目按本机原生工作路径聚合，不代表跨设备仓库身份 · 内容来自 Codex 与
          Claude Code 原生 JSONL · 终端默认在右侧网页面板中运行，不会弹出原生窗口
          <span data-testid="terminal-scope-note">
            {" "}
            · 仅管理由 AgentRepo 启动的终端；在 AgentRepo 之外启动的终端不在互斥保护范围内
          </span>
          <span data-testid="loopback-note">
            {" "}
            · 服务只监听本机回环地址（127.0.0.1），无认证、单用户；请勿通过反向代理或其他方式暴露到网络。
          </span>
        </footer>
      </main>

      {panelOpen && (
        <SessionPanel
          session={panelSession}
          launch={panelLaunch}
          launches={launches}
          onClose={closePanel}
        />
      )}

      {newOpen && (
        <NewSessionDialog
          projects={projectPaths}
          onClose={() => setNewOpen(false)}
          onViewTerminal={(launch) => {
            setNewOpen(false);
            viewLaunchTerminal(launch);
          }}
        />
      )}
    </div>
  );
}
