import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import { FolderOpen, GitBranch, Plus, RefreshCw, Trash2, SquareTerminal } from "lucide-react";
import type { RepositorySummary } from "./api";
import { pickDirectory } from "./directoryPicker";
import {
  basename,
  createLocalWorktree,
  describeWorktreeError,
  fetchLocalWorktrees,
  removeLocalWorktree,
  worktreeErrorCode,
  worktreeRepositories,
  type LocalGitCommit,
  type LocalWorktree,
  type LocalWorktreeSnapshot,
} from "./localWorktreeApi";
import {
  SCM_PADDING,
  SCM_ROW_HEIGHT,
  assignCommitLanes,
  laneClass,
  layoutScm,
  scmEdgePath,
  suggestWorktreePath,
} from "./scmGraph";

type Props = {
  /** Repository summaries from the directory read; only Git ones are offered. */
  repositories: RepositorySummary[];
  /** Active project filter, used to preselect the matching repository. */
  project: string;
  /** Working directory of the open session, used to follow the user's context. */
  selectedCwd?: string;
  /** Open the new-session dialog with this directory prefilled. */
  onNewSession: (cwd: string) => void;
};

function formatDate(value: string): string {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  return date.toLocaleString("zh-CN", {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
}

type BranchMode = "new" | "existing" | "detached";

/**
 * The Local worktree panel: the real worktrees of one Git repository plus its
 * read-only commit graph. Every mutation goes through the Local server, which
 * owns the safety rules (no path inside another worktree, no deleting the main
 * worktree, no deleting a directory a terminal is running in).
 */
export default function LocalWorktrees({
  repositories,
  project,
  selectedCwd,
  onNewSession,
}: Props) {
  const choices = useMemo(() => worktreeRepositories(repositories), [repositories]);
  const [repository, setRepository] = useState("");
  const [snapshot, setSnapshot] = useState<LocalWorktreeSnapshot>();
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [nonce, setNonce] = useState(0);
  const [picking, setPicking] = useState(false);
  const [pinned, setPinned] = useState(false);
  const [confirmPath, setConfirmPath] = useState("");

  const reload = useCallback(() => setNonce((current) => current + 1), []);

  // Follow the user's context: the active project or the open session's
  // directory selects the repository until the user picks one explicitly.
  useEffect(() => {
    if (choices.length === 0) {
      if (!pinned) setRepository("");
      return;
    }
    setRepository((current) => {
      if (pinned && current) return current;
      const byProject = project !== "all" ? choices.find((choice) => choice.key === project) : undefined;
      if (byProject) return byProject.path;
      if (selectedCwd) {
        const bySession = choices.find(
          (choice) => selectedCwd === choice.path || selectedCwd.startsWith(choice.path + "\\") ||
            selectedCwd.startsWith(choice.path + "/"),
        );
        if (bySession) return bySession.path;
      }
      if (current && choices.some((choice) => choice.path === current)) return current;
      return choices[0].path;
    });
  }, [choices, project, selectedCwd, pinned]);

  useEffect(() => {
    if (!repository) {
      setSnapshot(undefined);
      return;
    }
    const controller = new AbortController();
    setLoading(true);
    setError("");
    fetchLocalWorktrees(repository, controller.signal)
      .then((value) => {
        if (!controller.signal.aborted) setSnapshot(value);
      })
      .catch((cause) => {
        if (controller.signal.aborted) return;
        setSnapshot(undefined);
        setError(describeWorktreeError(cause));
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  }, [repository, nonce]);

  const chooseDirectory = async () => {
    if (picking) return;
    setPicking(true);
    setError("");
    try {
      const path = await pickDirectory(new AbortController().signal);
      if (path) {
        setPinned(true);
        setRepository(path);
        // An externally chosen path may not be in the summary list yet; the
        // server still validates it as a Git repository.
        reload();
      }
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setPicking(false);
    }
  };

  return (
    <section className="wt-panel" aria-label="本地工作树" data-testid="wt-panel">
      <div className="wt-toolbar">
        <label className="wt-repo-field">
          <span className="sr-only">选择仓库</span>
          <select
            aria-label="选择仓库"
            data-testid="wt-repo-select"
            value={repository}
            onChange={(event) => {
              setPinned(true);
              setRepository(event.target.value);
              setNotice("");
              setConfirmPath("");
            }}
          >
            {choices.map((choice) => (
              <option value={choice.path} key={choice.path}>
                {choice.label}
              </option>
            ))}
            {repository && !choices.some((choice) => choice.path === repository) && (
              <option value={repository}>{basename(repository)}</option>
            )}
          </select>
        </label>
        <button
          type="button"
          className="wt-icon"
          aria-label="选择本机仓库目录"
          title="选择本机仓库目录"
          data-testid="wt-pick-repo"
          disabled={picking}
          onClick={() => void chooseDirectory()}
        >
          <FolderOpen size={14} aria-hidden />
        </button>
        <button
          type="button"
          className="wt-icon"
          aria-label="刷新工作树"
          title="刷新工作树"
          data-testid="wt-refresh"
          onClick={reload}
        >
          <RefreshCw size={14} aria-hidden />
        </button>
      </div>

      {error && (
        <p className="wt-error" role="alert" data-testid="wt-error">
          {error}
        </p>
      )}

      {!repository ? (
        <div className="wt-empty" data-testid="wt-empty">
          <h2>还没有可管理的 Git 仓库</h2>
          <p>选择一个本机 Git 仓库，即可查看并创建 worktree。</p>
          <button type="button" data-testid="wt-pick-repo-empty" onClick={() => void chooseDirectory()}>
            选择目录…
          </button>
        </div>
      ) : loading && !snapshot ? (
        <p className="loading">正在读取工作树…</p>
      ) : snapshot ? (
        <WorktreeBody
          snapshot={snapshot}
          notice={notice}
          onNotice={setNotice}
          confirmPath={confirmPath}
          onConfirmPath={setConfirmPath}
          onChanged={reload}
          onNewSession={onNewSession}
        />
      ) : null}
    </section>
  );
}



type BodyProps = {
  snapshot: LocalWorktreeSnapshot;
  notice: string;
  onNotice: (value: string) => void;
  confirmPath: string;
  onConfirmPath: (value: string) => void;
  onChanged: () => void;
  onNewSession: (cwd: string) => void;
};

function WorktreeBody({ snapshot, notice, onNotice, confirmPath, onConfirmPath, onChanged, onNewSession }: BodyProps) {
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [formOpen, setFormOpen] = useState(false);
  // A form opened from a commit starts at that commit; the plain "+" button
  // keeps the default HEAD start so it is not silently tied to the selection.
  const [formFromCommit, setFormFromCommit] = useState(false);
  const [selectedSha, setSelectedSha] = useState("");

  const nodes = useMemo(() => assignCommitLanes(snapshot.commits), [snapshot.commits]);
  const layout = useMemo(() => layoutScm(nodes), [nodes]);
  const selected =
    layout.rows.find((row) => row.node.id === selectedSha) ?? layout.visibleRows[0];
  const selectedCommit = useMemo(
    () => snapshot.commits.find((commit) => commit.sha === selected?.node.id),
    [snapshot.commits, selected?.node.id],
  );

  const remove = async (worktree: LocalWorktree, force: boolean) => {
    if (busy) return;
    setBusy(worktree.path);
    setError("");
    onNotice("");
    try {
      await removeLocalWorktree(snapshot.repositoryRoot, worktree.path, force);
      onConfirmPath("");
      onNotice(`已删除工作树 ${basename(worktree.path)}`);
      onChanged();
    } catch (cause) {
      if (!force && worktreeErrorCode(cause) === "worktree_dirty") {
        onConfirmPath(worktree.path);
        return;
      }
      onConfirmPath("");
      setError(describeWorktreeError(cause));
    } finally {
      setBusy("");
    }
  };

  return (
    <>
      <div className="wt-section-head">
        <h2>
          工作树 <small>{snapshot.worktrees.length}</small>
        </h2>
        <button
          type="button"
          className="wt-new"
          data-testid="wt-new-button"
          aria-expanded={formOpen}
          onClick={() => {
            setFormOpen((open) => !open);
            setFormFromCommit(false);
            setError("");
          }}
        >
          <Plus size={13} aria-hidden />
          新建
        </button>
      </div>

      {error && (
        <p className="wt-error" role="alert" data-testid="wt-body-error">
          {error}
        </p>
      )}
      {notice && (
        <p className="wt-notice" role="status" data-testid="wt-notice">
          {notice}
        </p>
      )}

      {formOpen && (
        <WorktreeForm
          snapshot={snapshot}
          selectedCommit={selectedCommit}
          startFromSelection={formFromCommit}
          onCreated={(created) => {
            setFormOpen(false);
            onNotice(`已创建工作树 ${basename(created.path)}`);
            onChanged();
          }}
          onNewSession={(path) => {
            setFormOpen(false);
            onChanged();
            onNewSession(path);
          }}
          onError={setError}
        />
      )}

      <ul className="wt-list" data-testid="wt-list">
        {snapshot.worktrees.map((worktree) => {
          const active = worktree.activeLaunchCount > 0;
          return (
            <li
              className={`wt-item${worktree.isMain ? " main" : ""}`}
              key={worktree.path}
              data-testid="wt-item"
              data-main={worktree.isMain}
            >
              <div className="wt-item-head">
                <strong title={worktree.path}>{basename(worktree.path)}</strong>
                {worktree.isMain && <span className="wt-badge main">主工作树</span>}
                {active && (
                  <span className="wt-badge active" data-testid="wt-item-active">
                    {worktree.activeLaunchCount} 个终端
                  </span>
                )}
                {worktree.prunable && <span className="wt-badge stale">目录已失效</span>}
              </div>
              <code className="wt-item-path" data-testid="wt-item-path">
                {worktree.path}
              </code>
              <div className="wt-item-meta">
                <span className="wt-branch" data-testid="wt-item-branch">
                  {worktree.detached
                    ? `分离 HEAD ${worktree.head.slice(0, 7)}`
                    : worktree.branch || "未知分支"}
                </span>
                <span
                  className={`wt-state${worktree.prunable ? " stale" : !worktree.statusKnown ? " unknown" : worktree.dirty ? " dirty" : " clean"}`}
                  data-testid="wt-item-state"
                >
                  {worktree.prunable
                    ? "登记失效"
                    : !worktree.statusKnown
                      ? "状态未知"
                      : worktree.dirty
                        ? "有未提交改动"
                        : "干净"}
                </span>
              </div>
              <div className="wt-item-actions">
                <button
                  type="button"
                  data-testid="wt-item-open"
                  disabled={Boolean(busy) || worktree.bare}
                  onClick={() => onNewSession(worktree.path)}
                >
                  <SquareTerminal size={13} aria-hidden />
                  在此新建会话
                </button>
                {!worktree.isMain && (
                  <button
                    type="button"
                    className="wt-danger"
                    data-testid="wt-item-remove"
                    disabled={Boolean(busy) || active}
                    title={
                      active
                        ? "该工作树中仍有正在运行的终端，请先停止"
                        : "删除该工作树（不删除分支）；本进程启动的终端会阻止删除"
                    }
                    onClick={() => void remove(worktree, false)}
                  >
                    <Trash2 size={13} aria-hidden />
                    删除
                  </button>
                )}
              </div>
              {confirmPath === worktree.path && (
                <div className="wt-confirm" role="alertdialog" aria-label="确认强制删除工作树">
                  <p>该工作树含未提交改动，强制删除会丢弃这些文件；分支不会被删除。</p>
                  <div>
                    <button
                      type="button"
                      className="wt-danger"
                      data-testid="wt-force-remove"
                      disabled={Boolean(busy)}
                      onClick={() => void remove(worktree, true)}
                    >
                      强制删除
                    </button>
                    <button
                      type="button"
                      data-testid="wt-force-cancel"
                      onClick={() => onConfirmPath("")}
                    >
                      取消
                    </button>
                  </div>
                </div>
              )}
            </li>
          );
        })}
      </ul>

      <div className="scm">
        <div className="scm-head">
          <p className="scm-sample" role="note">
            只读提交图：{snapshot.repoName} · 分支 {snapshot.branches.length} 个 · 显示最近{" "}
            {snapshot.commits.length} 个提交。点击节点可选择创建工作树的起点。
          </p>
          <div className="scm-legend" aria-label="分支图例">
            <span className="scm-legend-item">
              <i className="scm-dot lane-0" aria-hidden />
              {snapshot.currentBranch || "HEAD"}
            </span>
            <span className="scm-legend-item">
              <i className="scm-dot lane-1" aria-hidden />
              分支 / 标签
            </span>
          </div>
        </div>
        {snapshot.commits.length === 0 ? (
          <p className="wt-empty-graph" data-testid="wt-empty-graph">
            该仓库还没有提交，先完成一次提交即可查看提交图并创建 worktree。
          </p>
        ) : (
          <>
            <div className="scm-scroll">
              <div
                className="scm-graph"
                data-testid="wt-graph"
                style={{ minWidth: layout.width, height: layout.height }}
              >
                <svg className="scm-svg" width={layout.width} height={layout.height} aria-hidden>
                  {layout.edges.map((edge) => (
                    <path
                      key={`${edge.childId}-${edge.parentId}`}
                      d={scmEdgePath(edge)}
                      className={`scm-edge ${laneClass(
                        layout.rows.find((row) => row.node.id === edge.childId)?.node.lane ?? 0,
                      )}`}
                    />
                  ))}
                  {layout.visibleRows.map((item) => (
                    <circle
                      key={item.node.id}
                      cx={item.x}
                      cy={item.y}
                      r={5}
                      className={`scm-node ${laneClass(item.node.lane)}${
                        item.node.id === selected?.node.id ? " selected" : ""
                      }`}
                    />
                  ))}
                </svg>
                <div className="scm-rows" style={{ paddingTop: SCM_PADDING }}>
                  {layout.visibleRows.map((item) => (
                    <button
                      key={item.node.id}
                      type="button"
                      className={`scm-row${item.node.id === selected?.node.id ? " selected" : ""}`}
                      style={{ height: SCM_ROW_HEIGHT, paddingLeft: layout.railWidth }}
                      aria-pressed={item.node.id === selected?.node.id}
                      aria-label={`${item.node.summary}，提交 ${item.node.sha}`}
                      data-node-id={item.node.sha}
                      onClick={() => setSelectedSha(item.node.id)}
                    >
                      <span className="scm-row-refs">
                        {item.node.refs?.map((ref) => (
                          <span key={`${ref.kind}-${ref.name}`} className={`scm-ref ${ref.kind}`}>
                            {ref.name}
                          </span>
                        ))}
                      </span>
                      <span className="scm-row-summary" title={item.node.summary}>
                        {item.node.summary}
                      </span>
                      <code className="scm-row-sha">{item.node.sha}</code>
                    </button>
                  ))}
                </div>
              </div>
            </div>
            {selectedCommit && (
              <div className="scm-detail" aria-label="提交详情" data-testid="wt-detail">
                <div className="scm-detail-head">
                  <strong>{selectedCommit.summary}</strong>
                  <code>{selectedCommit.short}</code>
                </div>
                <p>
                  第 {selected ? selected.row + 1 : 1} / {layout.rows.length} 个提交 ·{" "}
                  {formatDate(selectedCommit.date)}
                </p>
                <p>
                  父提交：
                  {selectedCommit.parents.length
                    ? selectedCommit.parents.map((sha) => sha.slice(0, 7)).join("、")
                    : "无（起点）"}
                  {selectedCommit.parents.length > 1 ? `（合并 ${selectedCommit.parents.length} 条历史）` : ""}
                </p>
                <p>
                  关联工作树：
                  {selectedCommit.worktrees.length
                    ? selectedCommit.worktrees.map((path) => basename(path)).join("、")
                    : "无"}
                </p>
                <div className="scm-actions">
                  <button
                    type="button"
                    data-testid="wt-create-from-commit"
                    onClick={() => {
                      setFormOpen(true);
                      setFormFromCommit(true);
                      setError("");
                    }}
                  >
                    <GitBranch size={13} aria-hidden />
                    从此提交创建工作树
                  </button>
                </div>
              </div>
            )}
          </>
        )}
      </div>
    </>
  );
}

type FormProps = {
  snapshot: LocalWorktreeSnapshot;
  selectedCommit?: LocalGitCommit;
  /** The form was opened from a commit row, so it starts at that commit. */
  startFromSelection: boolean;
  onCreated: (created: LocalWorktree) => void;
  onNewSession: (path: string) => void;
  onError: (message: string) => void;
};

function WorktreeForm({
  snapshot,
  selectedCommit,
  startFromSelection,
  onCreated,
  onNewSession,
  onError,
}: FormProps) {
  // A branch already checked out in another worktree cannot be checked out
  // twice, so the reusable list excludes it instead of failing after submit.
  const freeBranches = useMemo(() => {
    const taken = new Set(
      snapshot.worktrees.map((worktree) => worktree.branch).filter((name): name is string => Boolean(name)),
    );
    return snapshot.branches.filter((name) => !taken.has(name));
  }, [snapshot.branches, snapshot.worktrees]);
  const [mode, setMode] = useState<BranchMode>("new");
  const [branch, setBranch] = useState(selectedCommit ? `wt/${selectedCommit.short}` : "wt/new");
  const [existing, setExisting] = useState(freeBranches[0] ?? "");
  const [path, setPath] = useState("");
  const [pathTouched, setPathTouched] = useState(false);
  const [startAtSelected, setStartAtSelected] = useState(startFromSelection);
  const [openAfter, setOpenAfter] = useState(true);
  const [busy, setBusy] = useState(false);
  const pathRef = useRef<HTMLInputElement>(null);

  const startPoint = startAtSelected && selectedCommit ? selectedCommit.sha : "";
  const branchValue = mode === "detached" ? "" : mode === "existing" ? existing : branch;
  const slug = mode === "detached" ? (startAtSelected ? selectedCommit?.short ?? "" : "") : branchValue;

  // The suggested directory follows the branch until the user edits the field.
  useEffect(() => {
    if (pathTouched) return;
    setPath(suggestWorktreePath(snapshot.defaultParent, slug));
  }, [snapshot.defaultParent, slug, pathTouched]);

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (busy) return;
    if (mode !== "detached" && !branchValue.trim()) {
      onError(mode === "existing" ? "请选择要检出的分支" : "请填写新分支名");
      return;
    }
    setBusy(true);
    onError("");
    try {
      const created = await createLocalWorktree({
        repository: snapshot.repositoryRoot,
        path: path.trim(),
        branch: branchValue.trim(),
        createBranch: mode === "new",
        startPoint,
      });
      if (openAfter) onNewSession(created.worktree.path);
      else onCreated(created.worktree);
    } catch (cause) {
      onError(describeWorktreeError(cause));
    } finally {
      setBusy(false);
    }
  };

  return (
    <form className="wt-form" data-testid="wt-form" onSubmit={(event) => void submit(event)}>
      <label>
        分支模式
        <select
          aria-label="分支模式"
          data-testid="wt-form-mode"
          value={mode}
          onChange={(event) => setMode(event.target.value as BranchMode)}
        >
          <option value="new">新建分支</option>
          <option value="existing">检出已有分支</option>
          <option value="detached">分离 HEAD</option>
        </select>
      </label>

      {mode === "existing" ? (
        <label>
          已有分支
          <select
            aria-label="已有分支"
            data-testid="wt-form-existing"
            value={existing}
            onChange={(event) => setExisting(event.target.value)}
          >
            {freeBranches.length === 0 && <option value="">没有可检出的分支</option>}
            {freeBranches.map((name) => (
              <option value={name} key={name}>
                {name}
              </option>
            ))}
          </select>
        </label>
      ) : mode === "new" ? (
        <label>
          新分支名
          <input
            aria-label="新分支名"
            data-testid="wt-form-branch"
            value={branch}
            onChange={(event) => setBranch(event.target.value)}
            placeholder="例如 wt/fix-login"
          />
        </label>
      ) : null}

      <label>
        起点
        <select
          aria-label="起点"
          data-testid="wt-form-start"
          value={startAtSelected ? "selected" : "head"}
          onChange={(event) => setStartAtSelected(event.target.value === "selected")}
        >
          <option value="head">当前 HEAD（{snapshot.currentBranch || "分离"}）</option>
          {selectedCommit && (
            <option value="selected">
              选中提交 {selectedCommit.short} · {selectedCommit.summary.slice(0, 24)}
            </option>
          )}
        </select>
      </label>

      <label>
        目标目录
        <input
          aria-label="目标目录"
          data-testid="wt-form-path"
          ref={pathRef}
          value={path}
          onChange={(event) => {
            setPathTouched(true);
            setPath(event.target.value);
          }}
        />
      </label>
      <p className="wt-hint">
        默认建在仓库同级目录 <code>{snapshot.defaultParent}</code>；不会改动主工作树。
      </p>

      <label className="wt-check">
        <input
          type="checkbox"
          data-testid="wt-form-open"
          checked={openAfter}
          onChange={(event) => setOpenAfter(event.target.checked)}
        />
        创建后立即新建会话
      </label>

      <div className="wt-form-actions">
        <button type="submit" className="primary" data-testid="wt-form-submit" disabled={busy}>
          {busy ? "正在创建…" : "创建工作树"}
        </button>
        {pathTouched && (
          <button
            type="button"
            data-testid="wt-form-reset-path"
            onClick={() => {
              setPathTouched(false);
              pathRef.current?.focus();
            }}
          >
            恢复默认路径
          </button>
        )}
      </div>
    </form>
  );
}
