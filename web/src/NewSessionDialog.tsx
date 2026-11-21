import { useEffect, useMemo, useRef, useState } from "react";
import { FolderGit2, FolderOpen, Play, SquareTerminal, X } from "lucide-react";
import {
  api,
  resolveAgentOptions,
  type Agent,
  type AgentInfo,
  type Launch,
} from "./api";
import { isActiveLaunch, launchStatusLabels, useLaunchPoll } from "./launches";
import { usePrivateDialog } from "./privateRequests";
import { pickDirectory } from "./directoryPicker";

type Props = {
  /** Existing native project directories, offered as input suggestions. */
  projects: string[];
  /** Backend catalogue Agents from /api/status, falling back when absent. */
  agents?: AgentInfo[];
  onClose: () => void;
  /** Open the live browser terminal for a launch this dialog just created. */
  onViewTerminal?: (launch: Launch) => void;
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
  agents,
  onClose,
  onViewTerminal,
}: Props) {
  const agentOptions = useMemo(() => resolveAgentOptions(agents), [agents]);
  const [agent, setAgent] = useState<Agent>(() =>
    agentOptions.some((item) => item.name === "codex")
      ? "codex"
      : (agentOptions[0]?.name ?? "codex"),
  );
  useEffect(() => {
    if (agentOptions.length === 0) return;
    setAgent((current) => {
      if (agentOptions.some((item) => item.name === current)) return current;
      return agentOptions.some((item) => item.name === "codex")
        ? "codex"
        : agentOptions[0].name;
    });
  }, [agentOptions]);
  const [cwd, setCwd] = useState("");
  const [busy, setBusy] = useState(false);
  const [picking, setPicking] = useState(false);
  const [error, setError] = useState("");
  const [launch, setLaunch] = useState<Launch>();
  const dialog = usePrivateDialog(onClose);
  const pickAbort = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => pickAbort.current?.abort(), []);

  const chooseDirectory = async () => {
    if (picking || busy) return;
    const controller = new AbortController();
    pickAbort.current = controller;
    setPicking(true);
    setError("");
    try {
      const path = await pickDirectory(controller.signal);
      if (path) setCwd(path);
    } catch (cause) {
      if (cause instanceof DOMException && cause.name === "AbortError") return;
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      if (pickAbort.current === controller) pickAbort.current = undefined;
      setPicking(false);
    }
  };

  const launchID = launch?.id ?? "";
  const active = launch ? isActiveLaunch(launch) : false;

  // The worker owns the status file; poll /api/status until it stops changing
  // between opening, running and exited. This is the same source the session
  // cards use, not a second launch path.
  useLaunchPoll(launchID, active, setLaunch);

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

  const label = launch ? launchStatusLabels[launch.status] : "";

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
        ref={dialog}
        tabIndex={-1}
      >
        <header className="new-session-head">
          <div>
            <h2 id="new-session-title">新建会话</h2>
            <p>
              选择一个 Agent
              和一个已经存在的工作目录。这里不会创建分支、工作树或安全拦截。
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
            {onViewTerminal && (
              <p>
                <button
                  type="button"
                  className="terminal-link"
                  data-testid="new-session-terminal"
                  onClick={() => onViewTerminal(launch)}
                >
                  <SquareTerminal size={14} aria-hidden />
                  在面板中查看终端
                </button>
              </p>
            )}
            <p className="new-session-note" data-testid="catalog-pending">
              新会话暂时不会出现在目录中：Agent
              保存第一条原生记录后，关闭本窗口并点击“刷新”即可看到。
            </p>
            <p className="new-session-note" data-testid="login-hint">
              如果 Agent 尚未登录，请在右侧网页终端中完成登录或审批；AgentRepo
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
            <div className="agent-choices" role="group" aria-label="选择 Agent">
              <button
                type="button"
                aria-pressed={agent === "claude"}
                onClick={() => setAgent("claude")}
              >
                Claude Code
                <small>本机 Claude Code</small>
              </button>
              <button
                type="button"
                aria-pressed={agent === "codex"}
                onClick={() => setAgent("codex")}
              >
                Codex
                <small>本机 Codex</small>
              </button>
            </div>
            <label className="sr-only">
              Agent
              <select
                data-testid="new-session-agent"
                value={agent}
                onChange={(event) => setAgent(event.target.value as Agent)}
              >
                {agentOptions.map((item) => (
                  <option key={item.name} value={item.name}>
                    {item.display}
                  </option>
                ))}
              </select>
            </label>
            <div className="path-field">
              <label htmlFor="new-session-cwd-input">
                工作目录（绝对路径，必须已存在）
              </label>
              <div className="path-input-row">
                <input
                  id="new-session-cwd-input"
                  required
                  data-testid="new-session-cwd"
                  aria-label="工作目录"
                  value={cwd}
                  onChange={(event) => setCwd(event.target.value)}
                  placeholder="例如 D:\project\my-app"
                  list="new-session-projects"
                />
                <button
                  type="button"
                  className="path-browse"
                  data-testid="new-session-browse"
                  aria-label="浏览本机目录"
                  disabled={picking || busy}
                  onClick={() => void chooseDirectory()}
                >
                  <FolderOpen size={14} aria-hidden />
                  {picking ? "选择中…" : "浏览…"}
                </button>
              </div>
              <datalist id="new-session-projects">
                {projects.map((path) => (
                  <option value={path} key={path} />
                ))}
              </datalist>
            </div>
            <p className="new-session-note">
              目录必须已存在，且不会被自动创建。可以点击“浏览…”在本机打开系统目录选择器；
              浏览器无法自行获取绝对路径，也可以直接粘贴完整路径。
            </p>
            <p className="new-session-note" data-testid="login-hint">
              如果 Agent 尚未登录，请在右侧网页终端中完成登录或审批；AgentRepo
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
                {busy ? "正在启动…" : "启动终端"}
              </button>
            </div>
          </form>
        )}
      </section>
    </>
  );
}
