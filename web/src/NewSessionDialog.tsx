import { useEffect, useState } from "react";
import { FolderGit2, Play, X } from "lucide-react";
import { api, type Agent, type Launch, type Status } from "./api";

const statusLabels: Record<string, string> = {
  opening: "正在打开原生终端…",
  running: "原生终端运行中",
  exited: "原生终端已退出",
  failed: "原生终端启动失败",
  unknown: "原生终端状态未知，请确认原窗口",
};

const POLL_MS = 1500;

type Props = {
  /** Existing native project directories, offered as input suggestions. */
  projects: string[];
  onClose: () => void;
  /**
   * Builds the terminal-view link once that view exists (#9). Without it the
   * dialog only reports the launch status and says where to look.
   */
  terminalHref?: (id: string) => string;
};

/**
 * New-session form: Agent plus an existing working directory. It posts to
 * /api/new, which reuses the same worker/PTY launch path as "继续会话"; after
 * the launch it reports the worker status and where the session will appear.
 *
 * It deliberately does not detect login state: the native Agent owns login and
 * approval, so the only honest behavior is to tell the user to finish it in the
 * native window.
 */
export default function NewSessionDialog({
  projects,
  onClose,
  terminalHref,
}: Props) {
  const [agent, setAgent] = useState<Agent>("codex");
  const [cwd, setCwd] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [launch, setLaunch] = useState<Launch>();

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  const launchID = launch?.id ?? "";
  const active = launch?.status === "opening" || launch?.status === "running";

  // The worker owns the status file; poll /api/status until it stops changing
  // between opening, running and exited. This is the same source the session
  // cards use, not a second launch path.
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

  const submit = async () => {
    const path = cwd.trim();
    if (!path) {
      setError("请填写已存在的工作目录");
      return;
    }
    setBusy(true);
    setError("");
    try {
      const created = await api<Launch>("/new", "POST", { agent, cwd: path });
      setLaunch(created);
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setBusy(false);
    }
  };

  const reset = () => {
    setLaunch(undefined);
    setError("");
  };

  const href = launch && terminalHref ? terminalHref(launch.id) : "";
  const label = launch ? (statusLabels[launch.status] ?? launch.status) : "";

  return (
    <>
      <button
        className="new-session-backdrop"
        aria-label="关闭新建会话"
        onClick={onClose}
      />
      <section
        className="new-session-dialog"
        data-testid="new-session-dialog"
        role="dialog"
        aria-modal="true"
        aria-labelledby="new-session-title"
      >
        <header className="new-session-head">
          <div>
            <h2 id="new-session-title">新建会话</h2>
            <p>
              选择一个 Agent 和一个已存在的工作目录。新建与继续会话使用同一条
              原生终端路径，网页终端可查看同一个进程。
            </p>
          </div>
          <button className="icon" onClick={onClose} aria-label="关闭新建会话">
            <X size={16} aria-hidden />
          </button>
        </header>

        {launch ? (
          <div className="new-session-result" data-testid="new-session-result">
            <p
              className={`launch-status ${launch.status}`}
              role="status"
              data-testid="new-session-status"
            >
              {label}
              {launch.status === "failed" && launch.error
                ? `：${launch.error}`
                : ""}
            </p>
            <p className="new-session-facts">
              <FolderGit2 size={14} aria-hidden />
              <code>{launch.cwd}</code>
              <span className="agent-badge">{launch.agent}</span>
            </p>
            {href ? (
              <p>
                <a className="terminal-link" href={href}>
                  在网页查看终端
                </a>
              </p>
            ) : (
              <p className="new-session-note" data-testid="terminal-view-pending">
                网页终端视图尚未启用；当前请在弹出的原生终端窗口查看和操作。
              </p>
            )}
            <p className="new-session-note" data-testid="catalog-pending">
              新会话暂时不会出现在目录中：Agent
              保存第一条原生记录后，关闭本窗口并点击“刷新”即可看到。
            </p>
            <p className="new-session-note" data-testid="login-hint">
              如果 Agent 尚未登录，请在弹出的原生终端窗口内完成登录或审批；AgentRepo
              不会代为登录，也不会检测登录状态。
            </p>
            <div className="new-session-actions">
              <button onClick={reset}>
                <Play size={15} aria-hidden />
                再建一个
              </button>
              <button className="primary" onClick={onClose}>
                关闭
              </button>
            </div>
          </div>
        ) : (
          <form
            className="new-session-form"
            onSubmit={(event) => {
              event.preventDefault();
              void submit();
            }}
          >
            <label>
              Agent
              <select
                data-testid="new-session-agent"
                value={agent}
                onChange={(event) => setAgent(event.target.value as Agent)}
              >
                <option value="codex">Codex</option>
                <option value="claude">Claude Code</option>
              </select>
            </label>
            <label>
              工作目录（绝对路径）
              <input
                autoFocus
                required
                data-testid="new-session-cwd"
                aria-label="工作目录"
                value={cwd}
                onChange={(event) => setCwd(event.target.value)}
                placeholder="例如 D:\project\my-app"
                list="new-session-projects"
              />
              <datalist id="new-session-projects">
                {projects.map((path) => (
                  <option value={path} key={path} />
                ))}
              </datalist>
            </label>
            <p className="new-session-note">
              目录必须已存在，且不会被自动创建。浏览器不会暴露原生目录选择器的绝对
              路径，因此这里只提供已发现项目的路径建议，也可以直接粘贴完整路径。
            </p>
            <p className="new-session-note" data-testid="login-hint">
              如果 Agent 尚未登录，请在弹出的原生终端窗口内完成登录或审批；AgentRepo
              不会代为登录，也不会检测登录状态。
            </p>
            {error && (
              <p
                className="banner error"
                role="alert"
                data-testid="new-session-error"
              >
                {error}
              </p>
            )}
            <div className="new-session-actions">
              <button type="button" onClick={onClose}>
                取消
              </button>
              <button
                type="submit"
                className="primary"
                disabled={busy}
                data-testid="new-session-submit"
              >
                <Play size={15} aria-hidden />
                {busy ? "正在启动…" : "启动原生终端"}
              </button>
            </div>
          </form>
        )}
      </section>
    </>
  );
}
