import { useState } from "react";
import { ChevronDown, Folder, MoreHorizontal, Star } from "lucide-react";
import { agentName, type Launch, type Session, type RepositorySummary } from "./api";
import LaunchStatus from "./LaunchStatus";
import SessionActions from "./SessionActions";
import { launchStatusLabels, pickSessionLaunch } from "./launches";

export function projectName(path: string): string {
  return path.split(/[\\/]/).filter(Boolean).at(-1) || path;
}

function formatTime(value: string): string {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  const now = new Date();
  return date.toLocaleString(
    "zh-CN",
    date.toDateString() === now.toDateString()
      ? { hour: "2-digit", minute: "2-digit", hour12: false }
      : { month: "2-digit", day: "2-digit" },
  );
}

function groupByProject(sessions: Session[]): Array<[string, Session[]]> {
  const groups = new Map<string, Session[]>();
  for (const session of sessions) {
    const project = session.repoKey || session.project || "未知工作目录";
    const bucket = groups.get(project);
    if (bucket) bucket.push(session);
    else groups.set(project, [session]);
  }
  return [...groups.entries()];
}

type Props = {
  repositories?: RepositorySummary[];
  sessions: Session[];
  query?: string;
  hiddenMatches?: number;
  selectedKey?: string;
  onSelect?: (session: Session) => void;
  launches: Launch[];
  onViewTerminal?: (session: Session) => void;
  hiddenView: boolean;
  favoritesView?: boolean;
  onShowHidden?: () => void;
  onSaved: (session: Session) => void;
  onError: (message: string) => void;
};

export default function SessionList({
  repositories = [],
  sessions,
  query = "",
  hiddenMatches = 0,
  selectedKey,
  onSelect,
  launches,
  onViewTerminal,
  hiddenView,
  favoritesView = false,
  onShowHidden,
  onSaved,
  onError,
}: Props) {
  const [collapsed, setCollapsed] = useState<Set<string>>(new Set());
  const [menuKey, setMenuKey] = useState("");
  if (sessions.length === 0) {
    return (
      <div
        className="empty sidebar-empty"
        data-testid={query ? "search-empty" : "empty-state"}
      >
        <h2>
          {query
            ? "没有匹配的会话"
            : hiddenView
              ? "没有隐藏的会话"
              : favoritesView
                ? "还没有收藏的会话"
                : "没有发现本地会话"}
        </h2>
        <p data-testid={query ? "search-scope" : undefined}>
          {query
            ? `没有匹配“${query}”的会话。搜索范围为当前视图的标题、工作路径与原生 ID，不区分大小写。`
            : hiddenView
              ? "隐藏的会话会保留在原生目录中，可在这里恢复。"
              : favoritesView
                ? "在会话选项中收藏，方便下次快速找到。"
                : "新建会话，或在使用 Codex / Claude Code 后刷新。"}
        </p>
        {query && hiddenMatches > 0 && (
          <>
            <p data-testid="hidden-match-hint">
              另有 {hiddenMatches} 个已隐藏会话匹配，切换到「已隐藏」可以查看。
            </p>
            <button
              type="button"
              onClick={onShowHidden}
              data-testid="show-hidden-matches"
            >
              查看已隐藏的匹配
            </button>
          </>
        )}
      </div>
    );
  }

  return (
    <div className="session-groups">
      {groupByProject(sessions).map(([project, items]) => {
        const repository = repositories.find((repo) => repo.repoKey === project);
        const name = repository?.name || items[0]?.repoName || projectName(project);
        // Search always reveals results, without discarding the user's folds.
        const folded = !query && collapsed.has(project);
        return (
          <section
            className="project-group"
            data-testid="project-group"
            aria-label={`项目 ${repository?.localOnly ? items[0]?.project : project}`}
            key={project}
          >
            <button
              className="project-heading"
              type="button"
              aria-expanded={!folded}
              aria-label={`${folded ? "展开" : "折叠"}项目 ${name}`}
              title={repository?.localOnly ? items[0]?.project : project}
              onClick={() =>
                setCollapsed((previous) => {
                  const next = new Set(previous);
                  if (next.has(project)) next.delete(project);
                  else next.add(project);
                  return next;
                })
              }
            >
              <ChevronDown
                size={13}
                className={folded ? "folded" : ""}
                aria-hidden
              />
              <Folder size={15} aria-hidden />
              <span className="project-name">{name}</span>
              {repository?.localOnly && <span className="repo-local-only" data-testid="repo-local-only">仅限本机</span>}
              <span className="project-count">{items.length}</span>
              <span className="sr-only" data-testid="project-path">
                {repository?.localOnly ? items[0]?.project : project}
              </span>
            </button>
            {!folded && repository && (
              <div className="repo-workspaces" data-testid="repo-workspaces">
                {repository.workspaces.map((workspace) => (
                  <div className="repo-workspace" key={`${workspace.deviceId}:${workspace.cwd}`}>
                    <div><strong>{workspace.deviceName || workspace.deviceId}</strong> · {workspace.online ? "在线" : "离线"}</div>
                    <code title={workspace.cwd}>{workspace.cwd || "未知工作目录"}</code>
                    {workspace.isGit ? (
                      <div>
                        <code title={workspace.headSha}>{workspace.headSha ? workspace.headSha.slice(0, 12) : "无 HEAD"}</code>
                        {" · "}{workspace.statusKnown ? (workspace.clean ? "干净" : "有未提交改动") : "状态未知"}
                      </div>
                    ) : <div>Git 元数据不可用</div>}
                  </div>
                ))}
              </div>
            )}
            {!folded && (
              <div className="session-cards">
                {[...items]
                  .sort((a, b) => Number(b.favorite) - Number(a.favorite))
                  .map((session) => {
                    const selected = session.key === selectedKey;
                    const menuOpen = session.key === menuKey;
                    const launch = pickSessionLaunch(launches, session);
                    return (
                      <article
                        className={`session-card${selected ? " selected" : ""}${menuOpen ? " options-open" : ""}`}
                        data-testid="session-card"
                        data-favorite={session.favorite}
                        data-hidden={session.hidden}
                        key={session.key}
                      >
                        <div className="session-row-main">
                          <button
                            type="button"
                            className="session-select"
                            aria-pressed={selected}
                            aria-label={`打开“${session.title}”的会话面板`}
                            title={session.title}
                            onClick={() => onSelect?.(session)}
                          >
                            {session.favorite && (
                              <span
                                className="pinned-badge"
                                data-testid="pinned-badge"
                              >
                                <Star
                                  size={12}
                                  aria-hidden
                                  fill="currentColor"
                                />
                                <span className="sr-only">已收藏</span>
                              </span>
                            )}
                            <span
                              className="session-row-title"
                              data-testid="session-title"
                            >
                              {session.title}
                            </span>
                            <time
                              dateTime={session.updated}
                              className="session-row-time"
                            >
                              {formatTime(session.updated)}
                            </time>
                          </button>
                          <button
                            type="button"
                            className="session-options"
                            data-testid="session-options"
                            aria-label={`会话选项：${session.title}`}
                            aria-expanded={menuOpen}
                            aria-controls={`session-options-${session.key}`}
                            title="会话选项"
                            onClick={() =>
                              setMenuKey(menuOpen ? "" : session.key)
                            }
                          >
                            <MoreHorizontal size={16} aria-hidden />
                          </button>
                        </div>
                        <div className="session-row-meta">
                          <span className={`session-agent ${session.agent}`}>
                            {agentName(session.agent)}
                          </span>
                          {session.deviceName && <span title={session.cwd}>{session.deviceName}</span>}
                          <span
                            className={`session-status-summary ${launch?.status ?? ""}`}
                          >
                            {launch &&
                            [
                              "opening",
                              "running",
                              "unknown",
                              "failed",
                            ].includes(launch.status)
                              ? launchStatusLabels[launch.status]
                              : ""}
                          </span>
                        </div>
                        <div
                          className="session-options-content"
                          id={`session-options-${session.key}`}
                          hidden={!menuOpen}
                          onKeyDown={(event) => {
                            if (event.key === "Escape") {
                              event.stopPropagation();
                              setMenuKey("");
                              event.currentTarget.parentElement
                                ?.querySelector<HTMLButtonElement>(
                                  ".session-options",
                                )
                                ?.focus();
                            }
                          }}
                        >
                          <dl className="session-facts">
                            <div>
                              <dt>工作路径</dt>
                              <dd>
                                <code data-testid="session-cwd">
                                  {session.cwd || "—"}
                                </code>
                              </dd>
                            </div>
                            <div>
                              <dt>原生 ID</dt>
                              <dd>
                                <code data-testid="session-id">
                                  {session.id}
                                </code>
                              </dd>
                            </div>
                            <div>
                              <dt>文件大小</dt>
                              <dd data-testid="session-size">
                                {session.size < 1024
                                  ? `${session.size} B`
                                  : session.size < 1024 * 1024
                                    ? `${(session.size / 1024).toFixed(1)} KB`
                                    : `${(session.size / (1024 * 1024)).toFixed(1)} MB`}
                              </dd>
                            </div>
                          </dl>
                          <SessionActions
                            session={session}
                            onSaved={onSaved}
                            onError={onError}
                          />
                          <LaunchStatus
                            session={session}
                            launches={launches}
                            onViewTerminal={
                              onViewTerminal
                                ? () => onViewTerminal(session)
                                : undefined
                            }
                          />
                        </div>
                      </article>
                    );
                  })}
              </div>
            )}
          </section>
        );
      })}
    </div>
  );
}
