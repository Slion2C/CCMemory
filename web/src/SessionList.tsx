import { Star } from "lucide-react";
import { agentName, type Launch, type Session } from "./api";
import LaunchStatus from "./LaunchStatus";
import SessionActions from "./SessionActions";

function formatTime(value: string): string {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleString("zh-CN", {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
}

function formatSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return "—";
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

// Favorites pin to the top of their project group; Array.prototype.sort is
// stable, so sessions that share a favorite state keep the API's newest-first
// order.
function favoriteFirst(items: Session[]): Session[] {
  return [...items].sort(
    (a, b) => Number(b.favorite) - Number(a.favorite),
  );
}

function groupByProject(sessions: Session[]): Array<[string, Session[]]> {
  const groups = new Map<string, Session[]>();
  for (const session of sessions) {
    const project = session.project || "未知工作目录";
    const bucket = groups.get(project);
    if (bucket) bucket.push(session);
    else groups.set(project, [session]);
  }
  return [...groups.entries()];
}

type Props = {
  sessions: Session[];
  query?: string;
  hiddenMatches?: number;
  selectedKey?: string;
  onSelect?: (session: Session) => void;
  /** Polled /api/status view, shared with the right-hand panel. */
  launches: Launch[];
  /** Open the panel on this session's terminal tab. */
  onViewTerminal?: (session: Session) => void;
  hiddenView: boolean;
  onShowHidden?: () => void;
  onSaved: (session: Session) => void;
  onError: (message: string) => void;
};

export default function SessionList({
  sessions,
  query = "",
  hiddenMatches = 0,
  selectedKey,
  onSelect,
  launches,
  onViewTerminal,
  hiddenView,
  onShowHidden,
  onSaved,
  onError,
}: Props) {
  if (sessions.length === 0) {
    // A search miss is a normal empty result, never an error. The query is
    // echoed so the user can see what was actually matched, and the scope rule
    // is stated because hidden sessions live in a separate view.
    if (query) {
      return (
        <div className="empty" data-testid="search-empty">
          <h2>没有匹配的会话</h2>
          <p data-testid="search-scope">
            没有匹配“{query}”的会话。搜索范围为当前视图的标题、工作路径与原生
            ID，不区分大小写。
          </p>
          {hiddenMatches > 0 && (
            <>
              <p data-testid="hidden-match-hint">
                另有 {hiddenMatches} 个已隐藏会话匹配，切换到「已隐藏」可以查看。
              </p>
              <button type="button" onClick={onShowHidden} data-testid="show-hidden-matches">
                查看已隐藏的匹配
              </button>
            </>
          )}
        </div>
      );
    }
    return (
      <div className="empty" data-testid="empty-state">
        <h2>{hiddenView ? "没有隐藏的会话" : "没有发现本地会话"}</h2>
        <p>
          {hiddenView
            ? "在会话卡片上点击“隐藏”后，可在这里找到并恢复。"
            : "使用 Codex 或 Claude Code 产生一次会话后点击“刷新”。目录只读取本机原生 JSONL 记录，不会修改或移动任何文件。"}
        </p>
      </div>
    );
  }

  return (
    <div className="session-groups">
      {groupByProject(sessions).map(([project, items]) => (
        <section
          className="project-group"
          data-testid="project-group"
          aria-label={`项目 ${project}`}
          key={project}
        >
          <header className="project-heading">
            <h2 data-testid="project-path">{project}</h2>
            <span className="project-count">{items.length} 个会话</span>
          </header>
          <div className="session-cards">
            {favoriteFirst(items).map((session) => {
              const selected = session.key === selectedKey;
              return (
                <article
                  className={`session-card${selected ? " selected" : ""}`}
                  data-testid="session-card"
                  data-favorite={session.favorite}
                  data-hidden={session.hidden}
                  key={session.key}
                  role="button"
                  tabIndex={0}
                  aria-pressed={selected}
                  aria-label={`打开“${session.title}”的会话面板`}
                  onClick={() => onSelect?.(session)}
                  onKeyDown={(event) => {
                    // Only the card itself opens the history; keys typed in
                    // the rename input or pressed on an action button must
                    // keep their own behaviour.
                    if (event.target !== event.currentTarget) return;
                    if (event.key === "Enter" || event.key === " ") {
                      event.preventDefault();
                      onSelect?.(session);
                    }
                  }}
                >
                  <div className="card-top">
                    <span className={`agent-badge ${session.agent}`}>
                      {agentName(session.agent)}
                    </span>
                    <span className="card-meta">
                      {session.favorite && (
                        <span className="pinned-badge" data-testid="pinned-badge">
                          <Star size={12} aria-hidden fill="currentColor" />
                          已收藏
                        </span>
                      )}
                      <time dateTime={session.updated}>
                        {formatTime(session.updated)}
                      </time>
                    </span>
                  </div>
                  <h3 data-testid="session-title">{session.title}</h3>
                  <dl className="session-facts">
                    <div>
                      <dt>工作路径</dt>
                      <dd>
                        <code data-testid="session-cwd">{session.cwd || "—"}</code>
                      </dd>
                    </div>
                    <div>
                      <dt>原生 ID</dt>
                      <dd>
                        <code data-testid="session-id">{session.id}</code>
                      </dd>
                    </div>
                    <div>
                      <dt>文件大小</dt>
                      <dd data-testid="session-size">{formatSize(session.size)}</dd>
                    </div>
                  </dl>
                  <div onClick={(event) => event.stopPropagation()}>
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
                  <div onClick={(event) => event.stopPropagation()}>
                    <SessionActions
                      session={session}
                      onSaved={onSaved}
                      onError={onError}
                    />
                  </div>
                  <p className="card-hint">点击打开右侧会话面板（终端 / 历史）</p>
                </article>
              );
            })}
          </div>
        </section>
      ))}
    </div>
  );
}
