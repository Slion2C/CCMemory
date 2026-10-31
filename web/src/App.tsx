import { useCallback, useEffect, useMemo, useState } from "react";
import { EyeOff, FolderGit2, RefreshCw } from "lucide-react";
import { api, type Session } from "./api";
import HistoryPanel from "./HistoryPanel";
import MetadataBanner from "./MetadataBanner";
import SessionList from "./SessionList";
import Warnings from "./Warnings";

const REFRESH_INTERVAL_MS = 5000;

type View = "visible" | "hidden";

type SessionResponse = { sessions: Session[]; metadataError?: string };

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

  const load = useCallback(async (scan: boolean) => {
    try {
      if (scan) {
        const result = await api<{ warnings: string[] }>("/refresh", "POST");
        setWarnings(result.warnings);
      }
      const result = await api<SessionResponse>("/sessions");
      setSessions(result.sessions);
      setMetadataError(result.metadataError ?? "");
      setError("");
    } catch (cause) {
      setError("无法连接本地服务：" + String(cause));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load(true);
    const timer = window.setInterval(() => void load(true), REFRESH_INTERVAL_MS);
    return () => window.clearInterval(timer);
  }, [load]);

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

  const visible = useMemo(
    () =>
      project === "all"
        ? scoped
        : scoped.filter(
            (session) => (session.project || "未知工作目录") === project,
          ),
    [scoped, project],
  );

  // The history panel follows the live catalog entry so a refresh that lists a
  // newer size keeps the same session open; a removed session closes it.
  const selected = sessions.find((session) => session.key === selectedKey);
  const closeHistory = useCallback(() => setSelectedKey(""), []);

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

  const handleSaved = useCallback((updated: Session) => {
    setSessions((previous) =>
      previous.map((session) =>
        session.key === updated.key ? updated : session,
      ),
    );
  }, []);

  return (
    <div className="app">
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
            aria-pressed={view === "visible" && project === "all"}
            className={view === "visible" && project === "all" ? "selected" : ""}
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
              aria-pressed={project === path}
              className={project === path ? "selected" : ""}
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

        <footer className="sidebar-foot">
          只读扫描原生记录
          <br />
          <span>不修改任何会话文件</span>
        </footer>
      </aside>

      <main className="main">
        <header className="topbar">
          <div>
            <h1>{view === "hidden" ? "已隐藏的会话" : "本地会话"}</h1>
            <p>
              {view === "hidden"
                ? "隐藏的会话仍保留在原生目录中，恢复后回到项目列表。"
                : "按项目浏览本机 Codex 与 Claude Code 会话，可重命名、收藏或隐藏；显示名独立保存，不写入原生记录。"}
            </p>
          </div>
          <button
            className="primary"
            disabled={busy}
            onClick={() => void refresh()}
            aria-label="刷新会话"
          >
            <RefreshCw size={16} aria-hidden />
            刷新
          </button>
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
            selectedKey={selectedKey}
            onSelect={(session) => setSelectedKey(session.key)}
            hiddenView={view === "hidden"}
            onSaved={handleSaved}
            onError={setError}
          />
        )}

        <footer className="main-foot">
          每 5 秒刷新 · 会话内容来自 Codex 与 Claude Code 原生 JSONL
        </footer>
      </main>

      {selected && <HistoryPanel session={selected} onClose={closeHistory} />}
    </div>
  );
}
