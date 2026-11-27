import type { RepositorySummary, Session } from "./api";
import {
  isGeneratedDirName,
  isRunnerManagedPath,
  pathBase,
  pathParent,
} from "./hubWorkspaceModel.ts";

/** Local sessions resolved inside a Runner's own data directory are Hub
 * temporary workspaces, not projects of their own. */
export function isHubTempSession(session: Session): boolean {
  const project = session.project || session.cwd || "";
  if (isRunnerManagedPath(project)) return true;
  if ((session.repoKey ?? "").startsWith("local:hub:")) return true;
  return isGeneratedDirName(session.repoName ?? "");
}

export const HUB_TEMP_GROUP = "hub:temp";

/** Stable grouping key for one Local session, preserving repository identity
 * while keeping generated per-session cache directories under their parent. */
export function sessionGroupKey(session: Session): string {
  if (isHubTempSession(session)) return HUB_TEMP_GROUP;
  const repoKey = session.repoKey ?? "";
  if (repoKey.startsWith("git:")) return repoKey;
  const project = session.project || session.cwd || "";
  const leaf = pathBase(project);
  if (leaf && isGeneratedDirName(leaf)) {
    const parent = pathParent(project);
    if (parent) return `generated:${normalizePath(parent)}`;
  }
  return session.repoKey || session.project || "未知工作目录";
}

function normalizePath(path: string): string {
  return (path ?? "")
    .replace(/\\/g, "/")
    .replace(/\/+$/, "")
    .replace(/^([A-Za-z]):/, (_, drive: string) => `${drive.toLowerCase()}:`)
    .toLowerCase();
}

export function groupLocalSessions(
  sessions: Session[],
): Array<{ key: string; items: Session[] }> {
  const groups = new Map<string, Session[]>();
  for (const session of sessions) {
    const key = sessionGroupKey(session);
    const bucket = groups.get(key);
    if (bucket) bucket.push(session);
    else groups.set(key, [session]);
  }
  return [...groups.entries()].map(([key, items]) => ({ key, items }));
}

/** Operator-facing group title: never a raw generated id or `local:` key. */
export function sessionGroupName(
  key: string,
  items: Session[],
  repositories: RepositorySummary[],
): string {
  if (key === HUB_TEMP_GROUP) return "Hub 临时会话";
  const first = items[0];
  if (key.startsWith("generated:")) {
    const parent = pathParent(first?.project ?? "");
    return parent ? pathBase(parent) : "缓存会话";
  }
  const repository = repositories.find((repo) => repo.repoKey === key);
  const candidate =
    repository?.name ||
    first?.repoName ||
    pathBase(first?.project ?? "") ||
    key;
  if (isGeneratedDirName(candidate)) {
    const parent = pathParent(first?.project ?? "");
    return parent
      ? `${pathBase(parent)} · ${candidate.slice(0, 8)}`
      : `${candidate.slice(0, 8)}…`;
  }
  if (candidate.startsWith("local:")) {
    const project = pathBase(first?.project ?? "");
    return project || candidate;
  }
  return candidate;
}

/** Every repository a merged group covers; a normal group has at most one. */
export function groupRepositories(
  key: string,
  items: Session[],
  repositories: RepositorySummary[],
): RepositorySummary[] {
  if (key !== HUB_TEMP_GROUP)
    return repositories.filter((repo) => repo.repoKey === key);
  const keys = new Set(items.map((item) => item.repoKey).filter(Boolean));
  return repositories.filter((repo) => keys.has(repo.repoKey));
}

/** Directory report rows for one group, de-duplicated across merged repos. */
export function groupWorkspaces(
  repositories: RepositorySummary[],
): RepositorySummary["workspaces"] {
  const seen = new Map<string, RepositorySummary["workspaces"][number]>();
  for (const repository of repositories)
    for (const workspace of repository.workspaces ?? []) {
      const key = `${workspace.deviceId}:${normalizePath(workspace.cwd)}`;
      if (!seen.has(key)) seen.set(key, workspace);
    }
  return [...seen.values()];
}
