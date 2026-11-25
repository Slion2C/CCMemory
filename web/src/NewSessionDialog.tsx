import { useEffect, useMemo, useRef, useState } from "react";
import { FolderGit2, FolderOpen, GitBranch, Play, SquareTerminal, X } from "lucide-react";
import {
  api,
  resolveAgentOptions,
  type Agent,
  type AgentInfo,
  type Launch,
  type RepositorySummary,
} from "./api";
import { isActiveLaunch, launchStatusLabels, useLaunchPoll } from "./launches";
import { usePrivateDialog } from "./privateRequests";
import { pickDirectory } from "./directoryPicker";
import {
  basename,
  createLocalWorktree,
  describeWorktreeError,
  fetchLocalWorktrees,
  worktreeRepositories,
  type LocalWorktreeSnapshot,
} from "./localWorktreeApi";
import { suggestWorktreePath } from "./scmGraph";

type Props = {
  /** Existing native project directories, offered as input suggestions. */
  projects: string[];
  /** Backend catalogue Agents from /api/status, falling back when absent. */
  agents?: AgentInfo[];
  /** Repository summaries, used to offer local Git bases for a new worktree. */
  repositories?: RepositorySummary[];
  /** Working directory to prefill (for example a worktree just created). */
  initialCwd?: string;
  onClose: () => void;
  /** Open the live browser terminal for a launch this dialog just created. */
  onViewTerminal?: (launch: Launch) => void;
};

type WorkspaceMode = "existing" | "worktree";
type BranchMode = "new" | "existing";

/**
 * Branches that no worktree has checked out. Git refuses a second checkout of
 * the same branch, so the dialog only offers these.
 */
function freeBranchesOf(snapshot: LocalWorktreeSnapshot): string[] {
  const taken = new Set(
    snapshot.worktrees.map((worktree) => worktree.branch).filter((name): name is string => Boolean(name)),
  );
  return snapshot.branches.filter((name) => !taken.has(name));
}

/**
 * New-session form. It posts to /api/new, which reuses the same worker/PTY
 * launch path as "继续会话"; the optional worktree mode first asks the Local
 * server to create a real Git worktree and then launches in it. Both modes end
 * in the same launch record, so the browser terminal and the recent-launch list
 * behave identically.
 *
 * It deliberately does not detect login state: the native Agent owns login and
 * approval, so the only honest behavior is to tell the user to finish it in the
 * native window.
 */
export default function NewSessionDialog({
  projects,
  agents,
  repositories,
  initialCwd,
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

  const [mode, setMode] = useState<WorkspaceMode>("existing");
  const [cwd, setCwd] = useState(initialCwd ?? "");
  const [busy, setBusy] = useState(false);
  const [picking, setPicking] = useState(false);
  const [error, setError] = useState("");
  const [launch, setLaunch] = useState<Launch>();
  const dialog = usePrivateDialog(onClose);
  const pickAbort = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => pickAbort.current?.abort(), []);

  // Worktree mode state. The base directory is a Git repository; the server
  // validates it and supplies the default parent directory and branch list.
  const repoChoices = useMemo(() => worktreeRepositories(repositories ?? []), [repositories]);
  const [baseRepo, setBaseRepo] = useState("");
  const [baseInfo, setBaseInfo] = useState<LocalWorktreeSnapshot>();
  const [baseError, setBaseError] = useState("");
  const [branchMode, setBranchMode] = useState<BranchMode>("new");
  const [branch, setBranch] = useState("wt/new");
  const [existingBranch, setExistingBranch] = useState("");
  const [worktreePath, setWorktreePath] = useState("");
  const [pathTouched, setPathTouched] = useState(false);

  useEffect(() => {
    if (mode !== "worktree") return;
    setBaseRepo((current) => {
      if (current) return current;
      if (initialCwd) {
        const matched = repoChoices.find(
          (choice) =>
            initialCwd === choice.path ||
            initialCwd.startsWith(choice.path + "\\") ||
            initialCwd.startsWith(choice.path + "/"),
        );
        if (matched) return matched.path;
      }
      return repoChoices[0]?.path ?? "";
    });
  }, [mode, repoChoices, initialCwd]);

  useEffect(() => {
    if (mode !== "worktree" || !baseRepo) return;
    const controller = new AbortController();
    setBaseError("");
    fetchLocalWorktrees(baseRepo, controller.signal)
      .then((value) => {
        if (controller.signal.aborted) return;
        setBaseInfo(value);
        setExistingBranch((current) =>
          freeBranchesOf(value).includes(current) ? current : (freeBranchesOf(value)[0] ?? ""),
        );
      })
      .catch((cause) => {
        if (controller.signal.aborted) return;
        setBaseInfo(undefined);
        setBaseError(describeWorktreeError(cause));
      });
    return () => controller.abort();
  }, [mode, baseRepo]);

  const branchValue = branchMode === "new" ? branch : existingBranch;
  useEffect(() => {
    if (pathTouched || !baseInfo) return;
    setWorktreePath(suggestWorktreePath(baseInfo.defaultParent, branchValue));
  }, [baseInfo, branchValue, pathTouched]);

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

  const submitExisting = async () => {
    const path = cwd.trim();
    if (!path) {
      setError("请填写已存在的工作目录");
      return;
    }
    setBusy(true);
    setError("");
    try {
      setLaunch(await api<Launch>("/new", "POST", { agent, cwd: path }));
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setBusy(false);
    }
  };

  const submitWorktree = async () => {
    if (!baseRepo) {
      setError("请选择基线 Git 仓库");
      return;
    }
    if (!branchValue.trim()) {
      setError(branchMode === "new" ? "请填写新分支名" : "该仓库没有可检出的本地分支");
      return;
    }
    setBusy(true);
    setError("");
    let created = "";
    try {
      const result = await createLocalWorktree({
        repository: baseRepo,
        path: worktreePath.trim(),
        branch: branchValue.trim(),
        createBranch: branchMode === "new",
      });
      created = result.worktree.path;
    } catch (cause) {
      setError(describeWorktreeError(cause));
      setBusy(false);
      return;
    }
    try {
      setLaunch(await api<Launch>("/new", "POST", { agent, cwd: created }));
    } catch (cause) {
      // The worktree exists now; keep it usable instead of insisting on the
      // worktree form, which would only fail again because the path is taken.
      setMode("existing");
      setCwd(created);
      setError(
        `工作树已创建（${created}），但终端启动失败：${
          cause instanceof Error ? cause.message : String(cause)
        }`,
      );
    } finally {
      setBusy(false);
    }
  };

  const submit = async () => {
    if (mode === "worktree") await submitWorktree();
    else await submitExisting();
  };

  const reset = () => {
    setLaunch(undefined);
    setError("");
  };

  const label = launch ? launchStatusLabels[launch.status] : "";
  const worktreeReady =
    mode === "worktree" && Boolean(baseInfo) && !baseError && (baseInfo?.commits.length ?? 0) > 0;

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
              选择一个 Agent，以及一个已存在的工作目录或一个新的 Git 工作树。
              终端在网页中运行，关闭对话框不会结束终端进程。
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

            <div className="new-session-modes" role="group" aria-label="工作目录来源">
              <button
                type="button"
                aria-pressed={mode === "existing"}
                data-testid="new-session-mode-existing"
                onClick={() => {
                  setMode("existing");
                  setError("");
                }}
              >
                <FolderOpen size={14} aria-hidden />
                已有目录
              </button>
              <button
                type="button"
                aria-pressed={mode === "worktree"}
                data-testid="new-session-mode-worktree"
                onClick={() => {
                  setMode("worktree");
                  setError("");
                }}
              >
                <GitBranch size={14} aria-hidden />
                新建工作树
              </button>
            </div>

            {mode === "existing" ? (
              <>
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
                  目录必须已存在，且不会被自动创建。
                </p>
              </>
            ) : (
              <>
                <div className="path-field">
                  <label htmlFor="new-session-base-repo">基线 Git 仓库</label>
                  <div className="path-input-row">
                    <input
                      id="new-session-base-repo"
                      data-testid="new-session-base-repo"
                      aria-label="基线仓库"
                      value={baseRepo}
                      onChange={(event) => {
                        setBaseRepo(event.target.value);
                        setBaseInfo(undefined);
                        setPathTouched(false);
                      }}
                      placeholder="例如 D:\project\my-app"
                      list="new-session-repos"
                    />
                    <datalist id="new-session-repos">
                      {repoChoices.map((choice) => (
                        <option value={choice.path} key={choice.path}>
                          {choice.label}
                        </option>
                      ))}
                    </datalist>
                  </div>
                </div>
                {baseError && (
                  <p className="banner error" role="alert" data-testid="new-session-base-error">
                    {baseError}
                  </p>
                )}
                {baseInfo && (
                  <>
                    <div className="path-field">
                      <label htmlFor="new-session-branch-mode">分支</label>
                      <div className="path-input-row">
                        <select
                          id="new-session-branch-mode"
                          aria-label="分支来源"
                          data-testid="new-session-branch-mode"
                          value={branchMode}
                          onChange={(event) => setBranchMode(event.target.value as BranchMode)}
                        >
                          <option value="new">新建分支</option>
                          <option value="existing">检出已有分支</option>
                        </select>
                        {branchMode === "new" ? (
                          <input
                            aria-label="新分支名"
                            data-testid="new-session-branch"
                            value={branch}
                            onChange={(event) => setBranch(event.target.value)}
                            placeholder="例如 wt/fix-login"
                          />
                        ) : (
                          <select
                            aria-label="已有分支"
                            data-testid="new-session-existing-branch"
                            value={existingBranch}
                            onChange={(event) => setExistingBranch(event.target.value)}
                          >
                            {freeBranchesOf(baseInfo).length === 0 && (
                              <option value="">没有可检出的分支</option>
                            )}
                            {freeBranchesOf(baseInfo).map((name) => (
                              <option value={name} key={name}>
                                {name}
                              </option>
                            ))}
                          </select>
                        )}
                      </div>
                    </div>
                    <div className="path-field">
                      <label htmlFor="new-session-wt-path">工作树目录</label>
                      <input
                        id="new-session-wt-path"
                        aria-label="工作树目录"
                        data-testid="new-session-wt-path"
                        value={worktreePath}
                        onChange={(event) => {
                          setPathTouched(true);
                          setWorktreePath(event.target.value);
                        }}
                      />
                      <p className="new-session-note">
                        默认建在 <code>{baseInfo.defaultParent}</code>
                        ；从当前 HEAD 创建，不会改动主工作树，也不会删除分支。
                      </p>
                    </div>
                  </>
                )}
              </>
            )}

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
                disabled={busy || (mode === "worktree" && !worktreeReady)}
                data-testid="new-session-submit"
              >
                <Play size={15} aria-hidden />
                {busy
                  ? "正在启动…"
                  : mode === "worktree"
                    ? "创建工作树并启动"
                    : "启动终端"}
              </button>
            </div>
            {mode === "worktree" && baseInfo && baseInfo.commits.length === 0 && (
              <p className="new-session-note" data-testid="new-session-empty-repo">
                该仓库还没有提交，无法创建 worktree。
              </p>
            )}
            {mode === "worktree" && baseRepo && !baseInfo && !baseError && (
              <p className="new-session-note">正在读取仓库信息…</p>
            )}
            {mode === "worktree" && baseInfo && (
              <p className="new-session-note" data-testid="new-session-base-summary">
                {baseInfo.repoName} · 当前分支 {baseInfo.currentBranch || "分离 HEAD"} ·{" "}
                {baseInfo.worktrees.length} 个工作树
                {repoChoices.length > 1 ? ` · 可选基线 ${repoChoices.length} 个` : ""}
              </p>
            )}
            {mode === "worktree" && baseRepo && !baseInfo && baseError && (
              <p className="new-session-note">
                请选择一个本机已存在的 Git 仓库；{basename(baseRepo)} 无法作为工作树基线。
              </p>
            )}
            {mode === "worktree" && repoChoices.length === 0 && (
              <p className="new-session-note" data-testid="new-session-no-repos">
                还没有发现本机 Git 仓库，可直接填写仓库的绝对路径。
              </p>
            )}
          </form>
        )}
      </section>
    </>
  );
}
