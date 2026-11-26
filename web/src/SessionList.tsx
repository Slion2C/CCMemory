import { useEffect, useRef, useState } from "react";
import { ChevronDown, Folder, MoreHorizontal, Star, X } from "lucide-react";
import {
  agentName,
  type Launch,
  type RepositorySummary,
  type Session,
} from "./api";
import LaunchStatus from "./LaunchStatus";
import SessionActions from "./SessionActions";
import {
  isActiveLaunch,
  launchStatusLabels,
  pickSessionLaunch,
} from "./launches";
import {
  HUB_TEMP_GROUP,
  groupLocalSessions,
  groupRepositories,
  groupWorkspaces,
  sessionGroupName,
} from "./localSessionGroups";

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

/** Compact chip label; the full sentence stays in the tooltip and the panel. */
const launchChipLabels: Record<string, string> = {
  opening: "正在启动",
  running: "运行中",
  unknown: "状态未知",
  failed: "启动失败",
};

type Props = {
  repositories?: RepositorySummary[];
  sessions: Session[];
  query?: string;
  hiddenMatches?: number;
  selectedKey?: string;
  onSelect?: (session: Session) => void;
  onViewHistory?: (session: Session) => void;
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
  onViewHistory,
  launches,
  onViewTerminal,
  hiddenView,
  favoritesView = false,
  onShowHidden,
  onSaved,
  onError,
}: Props) {
  const [collapsed, setCollapsed] = useState<Set<string>>(new Set());
  const [detailsKey, setDetailsKey] = useState("");
  const detailsRef = useRef<HTMLElement>(null);
  const [menuKey, setMenuKey] = useState("");

  useEffect(() => {
    detailsRef.current?.focus();
  }, [detailsKey]);

  const closeDetails = (element: HTMLElement) => {
    element
      .closest(".project-group")
      ?.querySelector<HTMLElement>(".project-menu > summary")
      ?.focus();
    setDetailsKey("");
  };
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
      {groupLocalSessions(sessions).map(({ key: project, items }) => {
        const groupRepos = groupRepositories(project, items, repositories);
        const repository = groupRepos[0];
        const workspaces = groupWorkspaces(groupRepos);
        const name = sessionGroupName(project, items, repositories);
        const running = items.some((item) => {
          const launch = pickSessionLaunch(launches, item);
          return !!launch && isActiveLaunch(launch);
        });
        const identityPath =
          project === HUB_TEMP_GROUP
            ? (items[0]?.project ?? "")
            : repository?.localOnly
              ? items[0]?.project
              : project;
        // Local-only groups are addressed by their real path; a merged Hub
        // temporary group has no single path, so it uses its friendly name.
        const ariaProject =
          project === HUB_TEMP_GROUP
            ? name
            : repository?.localOnly
              ? (items[0]?.project ?? name)
              : project;
        // Search always reveals results, without discarding the user's folds.
        const folded = !query && collapsed.has(project);
        return (
          <section
            className="project-group"
            data-testid="project-group"
            aria-label={`项目 ${ariaProject}`}
            key={project}
          >
            <div className="project-header">
              <button
                className="project-heading"
                type="button"
                aria-expanded={!folded}
                aria-label={`${folded ? "展开" : "折叠"}项目 ${name}`}
                title={identityPath}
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
                {/* Local-only repositories are visible facts, not details-panel
                    trivia: the project heading must say why a group cannot be
                    shared across devices without opening the details panel. */}
                {repository?.localOnly ||
                items.some((item) => item.localOnly) ? (
                  <span className="repo-local-only">仅限本机</span>
                ) : null}
                {running && (
                  <span
                    className="project-running"
                    title="有会话在运行"
                    aria-label="有会话在运行"
                  />
                )}
                <span className="project-count">{items.length} 个会话</span>
                <span className="sr-only" data-testid="project-path">
                  {identityPath}
                </span>
              </button>
              <details
                className="project-menu"
                onBlur={(event) => {
                  if (
                    !event.currentTarget.contains(
                      event.relatedTarget as Node | null,
                    )
                  ) {
                    event.currentTarget.open = false;
                  }
                }}
                onKeyDown={(event) => {
                  if (event.key === "Escape") {
                    event.preventDefault();
                    event.stopPropagation();
                    event.currentTarget.open = false;
                    event.currentTarget.querySelector("summary")?.focus();
                  }
                }}
              >
                <summary
                  className="icon-button"
                  aria-label={`项目选项：${name}`}
                >
                  <MoreHorizontal size={16} aria-hidden />
                </summary>
                <div className="project-menu-popover">
                  <button
                    type="button"
                    onClick={(event) => {
                      const menu = event.currentTarget.closest("details");
                      if (menu) menu.open = false;
                      setDetailsKey(project);
                    }}
                  >
                    项目详情
                  </button>
                </div>
              </details>
            </div>
            <section
              className="project-details"
              aria-label={`项目详情：${name}`}
              hidden={detailsKey !== project}
              tabIndex={-1}
              ref={detailsKey === project ? detailsRef : undefined}
              onKeyDown={(event) => {
                if (event.key === "Escape") {
                  event.preventDefault();
                  event.stopPropagation();
                  closeDetails(event.currentTarget);
                }
              }}
            >
              <header>
                <strong>项目详情</strong>
                <button
                  type="button"
                  className="icon-button"
                  aria-label="关闭项目详情"
                  onClick={(event) => closeDetails(event.currentTarget)}
                >
                  <X size={14} aria-hidden />
                </button>
              </header>
              <p className="project-details-name">{name}</p>
              <p>
                仓库身份：
                <code>
                  {project === HUB_TEMP_GROUP
                    ? "Hub 临时工作区（不参与跨设备共享）"
                    : project}
                </code>
              </p>
              {repository?.localOnly && (
                <p>
                  <span
                    className="repo-local-only"
                    data-testid="repo-local-only"
                  >
                    仅限本机
                  </span>
                  ：未识别到可归并的远程仓库身份，不是访问权限设置。
                </p>
              )}
              <h3>目录报告 · {workspaces.length} 个目录</h3>
              <div className="repo-workspaces" data-testid="repo-workspaces">
                {workspaces.map((workspace) => (
                  <div
                    className="repo-workspace"
                    key={`${workspace.deviceId}:${workspace.cwd}`}
                  >
                    <div>
                      <strong>
                        {workspace.deviceName || workspace.deviceId}
                      </strong>{" "}
                      · {workspace.online ? "在线" : "离线"}
                    </div>
                    <code>{workspace.cwd || "未知工作目录"}</code>
                    {workspace.isGit ? (
                      <div>
                        <code>
                          {workspace.headSha
                            ? workspace.headSha.slice(0, 12)
                            : "无 HEAD"}
                        </code>
                        {" · "}
                        {workspace.statusKnown
                          ? workspace.clean
                            ? "干净"
                            : "有未提交改动"
                          : "状态未知"}
                      </div>
                    ) : (
                      <div>Git 元数据不可用</div>
                    )}
                  </div>
                ))}
                {!workspaces.length && <p>暂无目录报告。</p>}
              </div>
            </section>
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
                          <span className="session-meta-left">
                            <span
                              className={`session-agent session-agent-chip ${session.agent}`}
                            >
                              {agentName(session.agent)}
                            </span>
                            {session.deviceName && (
                              <span
                                className="session-device-chip"
                                title={session.cwd}
                              >
                                {session.deviceName}
                              </span>
                            )}
                          </span>
                          {launch && launchChipLabels[launch.status] && (
                            <span
                              className={`session-status-chip ${launch.status}`}
                              title={launchStatusLabels[launch.status]}
                            >
                              {launchChipLabels[launch.status]}
                            </span>
                          )}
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
                          {onViewHistory && (
                            <button
                              type="button"
                              className="session-history-action"
                              data-testid="session-history"
                              onClick={() => {
                                setMenuKey("");
                                onViewHistory(session);
                              }}
                            >
                              查看历史
                            </button>
                          )}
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
