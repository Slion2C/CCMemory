import { api, ApiError, type RepositorySummary } from "./api";

// Local-mode Git worktrees: the read model the sidebar worktree panel renders
// and the two mutations it can perform. The Hub has no such capability, so
// these helpers are only meaningful on the Local server.

/** One selectable Git repository on this machine. */
export type WorktreeRepository = { key: string; label: string; path: string };

/** The last path segment of a native path. */
export function basename(path: string): string {
  const parts = path.split(/[\\/]/).filter(Boolean);
  return parts.at(-1) || path;
}

/** Collapses repository summaries into the local Git directories that can host
 * a worktree. A repository without a Git workspace on this machine is not
 * offered: another device's directory cannot be used from here. */
export function worktreeRepositories(repositories: RepositorySummary[]): WorktreeRepository[] {
  const byPath = new Map<string, WorktreeRepository>();
  for (const repository of repositories) {
    const local = repository.workspaces.find(
      (workspace) => workspace.isGit && workspace.online && (workspace.worktreeRoot || workspace.cwd),
    );
    if (!local) continue;
    const path = local.worktreeRoot || local.cwd;
    if (byPath.has(path)) continue;
    byPath.set(path, {
      key: repository.repoKey,
      label: repository.name || basename(path),
      path,
    });
  }
  return [...byPath.values()].sort((left, right) => left.label.localeCompare(right.label));
}

/** One decoration on a commit: HEAD, a local branch or a tag. */
export type LocalGitRef = { kind: "head" | "branch" | "tag"; name: string };

/** One commit of the read-only graph. `parents` may name commits that the
 * server window did not include; {@link assignCommitLanes} drops those. */
export type LocalGitCommit = {
  sha: string;
  short: string;
  parents: string[];
  summary: string;
  date: string;
  refs: LocalGitRef[];
  /** Absolute worktree paths whose HEAD is this commit. */
  worktrees: string[];
};

/** One registered Git worktree. `activeLaunchCount` counts managed terminals
 * whose working directory is this worktree, which blocks removal. */
export type LocalWorktree = {
  path: string;
  head: string;
  branch?: string;
  detached: boolean;
  bare: boolean;
  isMain: boolean;
  dirty: boolean;
  statusKnown: boolean;
  locked: boolean;
  lockReason?: string;
  /** The directory is gone and only Git's registration remains. */
  prunable: boolean;
  pruneReason?: string;
  activeLaunchCount: number;
};

export type LocalWorktreeSnapshot = {
  repositoryRoot: string;
  mainRoot: string;
  repoName: string;
  /** Directory that receives new worktrees by default. */
  defaultParent: string;
  currentBranch?: string;
  worktrees: LocalWorktree[];
  branches: string[];
  commits: LocalGitCommit[];
};

export type CreateWorktreeInput = {
  repository: string;
  path?: string;
  branch?: string;
  createBranch?: boolean;
  startPoint?: string;
};

/** Machine-readable failure kinds the Local worktree routes return. */
export type WorktreeErrorCode =
  | "not_git_repo"
  | "invalid_worktree"
  | "worktree_conflict"
  | "worktree_dirty"
  | "worktree_locked"
  | "worktree_main"
  | "worktree_in_use";

export function worktreeErrorCode(cause: unknown): WorktreeErrorCode | "" {
  return cause instanceof ApiError ? ((cause.code ?? "") as WorktreeErrorCode | "") : "";
}

/** Next-step text for a failed worktree request. */
export function describeWorktreeError(cause: unknown): string {
  const message = cause instanceof Error ? cause.message : String(cause);
  switch (worktreeErrorCode(cause)) {
    case "not_git_repo":
      return `当前目录不是 Git 仓库：${message}`;
    case "worktree_in_use":
      return "该工作树中仍有正在运行的终端，请先停止后再删除。";
    default:
      return message;
  }
}

export function fetchLocalWorktrees(
  repository: string,
  signal?: AbortSignal,
  limit?: number,
): Promise<LocalWorktreeSnapshot> {
  const query = new URLSearchParams({ repo: repository });
  if (limit && limit > 0) query.set("limit", String(limit));
  return api<LocalWorktreeSnapshot>(`/local/worktrees?${query.toString()}`, "GET", undefined, { signal });
}

export function createLocalWorktree(
  input: CreateWorktreeInput,
  signal?: AbortSignal,
): Promise<{ worktree: LocalWorktree }> {
  return api<{ worktree: LocalWorktree }>("/local/worktrees", "POST", {
    repository: input.repository,
    path: input.path ?? "",
    branch: input.branch ?? "",
    createBranch: Boolean(input.createBranch),
    startPoint: input.startPoint ?? "",
  }, { signal });
}

export function removeLocalWorktree(
  repository: string,
  path: string,
  force: boolean,
  signal?: AbortSignal,
): Promise<{ removed: boolean }> {
  return api<{ removed: boolean }>("/local/worktrees/remove", "POST", { repository, path, force }, { signal });
}
