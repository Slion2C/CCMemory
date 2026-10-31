import { useCallback, useEffect, useMemo, useState } from "react";
import { FolderGit2, RefreshCw } from "lucide-react";
import { api, type Session } from "./api";
import HistoryPanel from "./HistoryPanel";
import SessionList from "./SessionList";

const REFRESH_INTERVAL_MS = 5000;

export default function App() {
  const [sessions, setSessions] = useState<Session[]>([]);
  const [warnings, setWarnings] = useState<string[]>([]);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [project, setProject] = useState("all");
  const [selectedKey, setSelectedKey] = useState("");

  const load = useCallback(async (scan: boolean) => {
    try {
      if (scan) {
        const result = await api<{ warnings: string[] }>("/refresh", "POST");
        setWarnings(result.warnings);
      }
      const result = await api<{ sessions: Session[] }>("/sessions");
      setSessions(result.sessions);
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

  const projects = useMemo(() => {
    const counts = new Map<string, number>();
    for (const session of sessions) {
      const name = session.project || "未知工作目录";
      counts.set(name, (counts.get(name) ?? 0) + 1);
    }
    return [...counts.entries()].sort(([a], [b]) => a.localeCompare(b));
  }, [sessions]);

  const visible = useMemo(
    () =>
      project === "all"
        ? sessions
        : sessions.filter(
            (session) => (session.project || "未知工作目录") === project,
          ),
    [sessions, project],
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
            aria-pressed={project === "all"}
            className={project === "all" ? "selected" : ""}
            onClick={() => setProject("all")}
          >
            <span>全部会话</span>
            <small>{sessions.length}</small>
          </button>
          <p className="section-label">项目目录</p>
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
          {projects.length === 0 && <p className="nav-hint">尚未发现项目</p>}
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
            <h1>本地会话</h1>
            <p>按项目浏览本机 Codex 与 Claude Code 会话，路径与原生 ID 保持原样显示。</p>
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

        {error && (
          <div className="banner error" role="alert">
            {error}
          </div>
        )}

        {warnings.length > 0 && (
          <details className="warnings">
            <summary>扫描提示（{warnings.length}）</summary>
            {warnings.map((warning, index) => (
              <p key={index}>{warning}</p>
            ))}
          </details>
        )}

        {loading ? (
          <p className="loading">正在读取本机会话…</p>
        ) : (
          <SessionList
            sessions={visible}
            selectedKey={selectedKey}
            onSelect={(session) => setSelectedKey(session.key)}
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
