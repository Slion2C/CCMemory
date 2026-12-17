import { useState } from "react";
import { Folder, FolderGit2, Search, X } from "lucide-react";
import type { ProjectSummary } from "./hubWorkspaceModel";

/** The project overview: one card per real project, while empty or
 * Hub-created placeholder projects stay behind an explicit toggle so a catalog
 * full of private `local:hub:<id>` rows no longer buries the real work. */
export default function HubProjectsBoard({
  summaries,
  onOpen,
  onCreate,
}: {
  summaries: { effective: ProjectSummary[]; placeholders: ProjectSummary[] };
  onOpen: (id: string) => void;
  onCreate?: () => void;
}) {
  const [query, setQuery] = useState("");
  const [showPlaceholders, setShowPlaceholders] = useState(false);
  const needle = query.trim().toLowerCase();
  const matches = (item: ProjectSummary) =>
    !needle || `${item.name} ${item.subtitle}`.toLowerCase().includes(needle);
  const effective = summaries.effective.filter(matches);
  const placeholders = summaries.placeholders.filter(matches);
  const visible = showPlaceholders
    ? [...effective, ...placeholders]
    : effective;
  const total = summaries.effective.length + summaries.placeholders.length;
  const placeholderNote = summaries.placeholders.length
    ? ` · ${summaries.placeholders.length} 个空/临时项目`
    : "";
  return (
    <section className="project-board" aria-label="项目与工作区">
      <div className="project-board-header">
        <div>
          <h2>项目与工作区</h2>
          <p className="panel-hint">
            {summaries.effective.length} 个有效项目{placeholderNote}
          </p>
        </div>
        <div className="project-board-tools">
          {onCreate && (
            <button type="button" className="primary" onClick={onCreate}>
              新建项目
            </button>
          )}
          {total > 0 && (
            <label className="hub-search-field">
              <Search size={14} aria-hidden />
              <input
                aria-label="搜索项目"
                placeholder="搜索项目或路径"
                value={query}
                onChange={(e) => setQuery(e.target.value)}
              />
              {query && (
                <button
                  type="button"
                  className="hub-search-clear"
                  aria-label="清空项目搜索"
                  onClick={() => setQuery("")}
                >
                  <X size={13} aria-hidden />
                </button>
              )}
            </label>
          )}
          {summaries.placeholders.length > 0 && (
            <button
              type="button"
              className="project-placeholder-toggle"
              aria-pressed={showPlaceholders}
              onClick={() => setShowPlaceholders((value) => !value)}
            >
              显示空/临时项目（{summaries.placeholders.length}）
            </button>
          )}
        </div>
      </div>
      {total === 0 && <p className="panel-hint">还没有可查看的项目。</p>}
      {total > 0 && visible.length === 0 && (
        <p className="panel-hint">没有匹配的项目。</p>
      )}
      {!effective.length &&
        !showPlaceholders &&
        summaries.placeholders.length > 0 &&
        !needle && (
          <p className="panel-hint">
            当前只有空工作区或 Hub 新建会话的临时占位项目；展开后可查看或清理。
          </p>
        )}
      {visible.length > 0 && (
        <div className="project-grid">
          {visible.map((item) => (
            <button
              key={item.id}
              type="button"
              className="project-card"
              data-project-kind={item.isPlaceholder ? "placeholder" : "project"}
              onClick={() => onOpen(item.id)}
            >
              <span className="project-card-head">
                {item.isEphemeral ? (
                  <Folder size={15} aria-hidden />
                ) : (
                  <FolderGit2 size={15} aria-hidden />
                )}
                <strong>{item.name}</strong>
                {item.isPlaceholder && (
                  <span className="project-card-badge">
                    {item.isEphemeral ? "临时占位" : "空工作区"}
                  </span>
                )}
                {item.activeSessionCount > 0 && (
                  <span
                    className="project-card-active"
                    title={`${item.activeSessionCount} 个运行中`}
                  >
                    {item.activeSessionCount} 运行中
                  </span>
                )}
              </span>
              {item.subtitle && (
                <code className="project-card-path" title={item.subtitle}>
                  {item.subtitle}
                </code>
              )}
              <span className="project-card-metrics">
                <span>{item.workspaceCount} 个工作区</span>
                <span>{item.sessionCount} 个会话</span>
                <span>
                  {item.totalRunners
                    ? `${item.onlineRunners}/${item.totalRunners} Runner 在线`
                    : "尚无工作区"}
                </span>
              </span>
            </button>
          ))}
        </div>
      )}
    </section>
  );
}
