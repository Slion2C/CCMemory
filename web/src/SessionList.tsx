import type { Session } from "./api";
import LaunchStatus from "./LaunchStatus";

const agentNames: Record<string, string> = {
  codex: "Codex",
  claude: "Claude Code",
};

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

export default function SessionList({
  sessions,
  selectedKey,
  onSelect,
}: {
  sessions: Session[];
  selectedKey?: string;
  onSelect?: (session: Session) => void;
}) {
  if (sessions.length === 0) {
    return (
      <div className="empty" data-testid="empty-state">
        <h2>没有发现本地会话</h2>
        <p>
          使用 Codex 或 Claude Code 产生一次会话后点击“刷新”。目录只读取本机原生
          JSONL 记录，不会修改或移动任何文件。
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
            {items.map((session) => {
              const selected = session.key === selectedKey;
              return (
                <article
                  className={`session-card${selected ? " selected" : ""}`}
                  data-testid="session-card"
                  key={session.key}
                  role="button"
                  tabIndex={0}
                  aria-pressed={selected}
                  aria-label={`查看“${session.title}”的对话历史`}
                  onClick={() => onSelect?.(session)}
                  onKeyDown={(event) => {
                    if (event.key === "Enter" || event.key === " ") {
                      event.preventDefault();
                      onSelect?.(session);
                    }
                  }}
                >
                  <div className="card-top">
                    <span className={`agent-badge ${session.agent}`}>
                      {agentNames[session.agent] ?? session.agent}
                    </span>
                    <time dateTime={session.updated}>
                      {formatTime(session.updated)}
                    </time>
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
                  <LaunchStatus session={session} />
                  <p className="card-hint">点击查看对话历史</p>
                </article>
              );
            })}
          </div>
        </section>
      ))}
    </div>
  );
}
