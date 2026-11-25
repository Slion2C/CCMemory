import { useEffect, useRef, useState } from "react";
import {
  ChevronDown,
  Folder,
  FolderGit2,
  KeyRound,
  MessageSquare,
  Monitor,
  MoreHorizontal,
  PanelLeft,
  Play,
  Plus,
  Search,
  Server,
  Square,
  X,
} from "lucide-react";
import { agentName, type DeviceInfo } from "./api";
import {
  leaseMode,
  parentKindLabel,
  sessionTitle,
  states,
  type Lease,
  type SessionFilter,
  type SessionGroup,
  type View,
} from "./hubWorkspaceModel";

/** Lease responsibility badge: observed updates vs managed execution. Text
 * always states the mode and holder, so color is never the only signal. */
function LeaseBadge({ lease, holder }: { lease?: Lease; holder?: string }) {
  const mode = leaseMode(lease);
  return (
    <span
      className={`lease-badge lease-${mode}`}
      title={
        mode === "managed"
          ? `执行租约${holder ? ` · ${holder}` : ""}`
          : mode === "observed"
            ? `观察租约${holder ? ` · ${holder}` : ""}`
            : "无有效租约"
      }
    >
      <span className="lease-dot" aria-hidden />
      <span className="lease-text">
        {mode === "managed"
          ? "执行租约"
          : mode === "observed"
            ? "观察租约"
            : "无有效租约"}
        {holder && mode !== "none" ? ` · ${holder}` : ""}
      </span>
    </span>
  );
}

type Props = {
  sessionGroups: SessionGroup[];
  foldedGroups: ReadonlySet<string>;
  viewsById: ReadonlyMap<string, View>;
  forkCountByParent: ReadonlyMap<string, number>;
  projectIds: ReadonlySet<string>;
  projectCount: number;
  sessionCount: number;
  activeSessionCount: number;
  onlineDevices: number;
  pendingCandidates: number;
  devices: DeviceInfo[];
  section: "sessions" | "candidates" | "projects";
  selected: string;
  admin: boolean;
  busy: boolean;
  query: string;
  sessionFilter: SessionFilter;
  setSessionFilter: (filter: SessionFilter) => void;
  setQuery: (value: string) => void;
  setGroupFolded: (key: string, folded: boolean) => void;
  setAllGroupsFolded: (folded: boolean) => void;
  setSelected: (id: string) => void;
  onStartInPlace: (view: View) => void;
  onStop: (view: View) => void;
  setSection: (section: "sessions" | "candidates" | "projects") => void;
  setProjectId: (id: string) => void;
  setCreating: (creating: boolean) => void;
  setDrawer: (open: boolean) => void;
  setTokensOpen: (open: boolean) => void;
  setMobileNavCollapsed: (collapsed: boolean) => void;
  deviceName: (id?: string) => string;
};

function SessionCard({
  v,
  selected,
  admin,
  busy,
  viewsById,
  forkCountByParent,
  deviceName,
  onSelect,
  onStartInPlace,
  onStop,
}: {
  v: View;
  selected: boolean;
  admin: boolean;
  busy: boolean;
  viewsById: ReadonlyMap<string, View>;
  forkCountByParent: ReadonlyMap<string, number>;
  deviceName: (id?: string) => string;
  onSelect: () => void;
  onStartInPlace: () => void;
  onStop: () => void;
}) {
  const [open, setOpen] = useState(false);
  const menuRef = useRef<HTMLDivElement>(null);
  const run = v.state.runs[v.state.currentRun ?? ""];
  const live = run?.state === "running" || run?.state === "initializing";
  const unknown = run?.state === "stop_unknown";
  useEffect(() => {
    if (!open) return;
    const close = (event: PointerEvent) => {
      if (!menuRef.current?.contains(event.target as Node)) setOpen(false);
    };
    document.addEventListener("pointerdown", close);
    return () => document.removeEventListener("pointerdown", close);
  }, [open]);
  return (
    <div
      className={`hub-session-card${selected ? " selected" : ""}`}
      data-testid="hub-session-card"
    >
      <button
        type="button"
        className={`hub-session-button lease-${leaseMode(v.state.lease)}${selected ? " selected" : ""}`}
        data-lease-mode={leaseMode(v.state.lease)}
        onClick={onSelect}
      >
        <strong className="hub-session-title">{sessionTitle(v)}</strong>
        <div className="hub-session-meta">
          <small className="hub-session-state">
            {agentName(v.agent)} ·{" "}
            {states[v.state.runs[v.state.currentRun ?? ""]?.state] ?? "未运行"}
          </small>
          <LeaseBadge
            lease={v.state.lease}
            holder={deviceName(v.state.lease?.runtime.deviceId)}
          />
        </div>
        {!!v.branches?.length && (
          <small className="hub-session-sub">
            {v.branches.length} 个检查点分支待处理
          </small>
        )}
        {v.state.parent ? (
          <small
            className="hub-session-relation"
            title={
              viewsById.get(v.state.parent.lineageId)?.title ??
              v.state.parent.lineageId
            }
          >
            {parentKindLabel(v.state.parent)}自：
            {viewsById.get(v.state.parent.lineageId)?.title ??
              v.state.parent.lineageId}
          </small>
        ) : forkCountByParent.has(v.id) ? (
          <small className="hub-session-sub">
            原会话 · {forkCountByParent.get(v.id)} 个分支
          </small>
        ) : null}
      </button>
      {admin && (
        <div className="hub-session-menu-wrap" ref={menuRef}>
          <button
            type="button"
            className="hub-session-menu-trigger"
            aria-label="会话操作"
            aria-haspopup="menu"
            aria-expanded={open}
            data-testid="hub-session-menu-trigger"
            onClick={(event) => {
              event.stopPropagation();
              setOpen((value) => !value);
            }}
          >
            <MoreHorizontal size={16} aria-hidden />
          </button>
          {open && (
            <div
              className="hub-session-menu"
              role="menu"
              data-testid="hub-session-menu"
            >
              <button
                type="button"
                role="menuitem"
                disabled={busy || live || unknown}
                title={
                  unknown
                    ? "停止状态未知，需先确认异常恢复"
                    : live
                      ? "会话正在运行"
                      : "用上次记录的原工作区直接启动"
                }
                onClick={() => {
                  setOpen(false);
                  onStartInPlace();
                }}
              >
                <Play size={14} aria-hidden />
                原位置启动
              </button>
              {live && (
                <button
                  type="button"
                  role="menuitem"
                  disabled={busy}
                  onClick={() => {
                    setOpen(false);
                    onStop();
                  }}
                >
                  <Square size={14} aria-hidden />
                  停止运行
                </button>
              )}
              <button
                type="button"
                role="menuitem"
                onClick={() => {
                  setOpen(false);
                  onSelect();
                }}
              >
                打开会话
              </button>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

/** The Hub catalog column: navigation, status strip, search and the grouped
 * session list. Pure props: no workspace state lives here. */
export default function HubSidebar({
  sessionGroups,
  foldedGroups,
  viewsById,
  forkCountByParent,
  projectIds,
  projectCount,
  sessionCount,
  activeSessionCount,
  onlineDevices,
  pendingCandidates,
  devices,
  section,
  selected,
  admin,
  busy,
  query,
  sessionFilter,
  setSessionFilter,
  setQuery,
  setGroupFolded,
  setAllGroupsFolded,
  setSelected,
  onStartInPlace,
  onStop,
  setSection,
  setProjectId,
  setCreating,
  setDrawer,
  setTokensOpen,
  setMobileNavCollapsed,
  deviceName,
}: Props) {
  const allFolded =
    sessionGroups.length > 0 &&
    sessionGroups.every((group) => foldedGroups.has(group.key));
  return (
    <aside className="hub-sidebar">
      <div className="hub-sidebar-top">
        <button
          type="button"
          className="hub-mobile-nav-collapse"
          data-testid="hub-mobile-nav-collapse"
          aria-label="收起会话与导航"
          onClick={() => setMobileNavCollapsed(true)}
        >
          <PanelLeft size={14} aria-hidden />
          收起会话导航
        </button>
        <nav
          className={`hub-nav-tabs${admin ? "" : " two-col"}`}
          aria-label="Hub 导航"
        >
          <button
            type="button"
            className={section === "sessions" ? "selected" : ""}
            aria-current={section === "sessions" ? "page" : undefined}
            aria-label="全部会话"
            title="全部会话"
            onClick={() => {
              setSection("sessions");
              setSelected("");
              setProjectId("");
              setCreating(false);
            }}
          >
            <MessageSquare size={14} aria-hidden />
            <span className="hub-nav-text">会话</span>
            <span className="hub-nav-badge" aria-hidden="true">
              {sessionCount}
            </span>
          </button>
          {admin && (
            <button
              type="button"
              className={section === "candidates" ? "selected" : ""}
              aria-current={section === "candidates" ? "page" : undefined}
              aria-label="Runner 本地会话"
              title="Runner 本地会话"
              onClick={() => {
                setSection("candidates");
                setSelected("");
                setProjectId("");
                setCreating(false);
              }}
            >
              <Monitor size={14} aria-hidden />
              <span className="hub-nav-text">本地</span>
              <span className="hub-nav-badge" aria-hidden="true">
                {pendingCandidates}
              </span>
            </button>
          )}
          <button
            type="button"
            className={section === "projects" ? "selected" : ""}
            aria-current={section === "projects" ? "page" : undefined}
            aria-label="项目与工作区"
            title="项目与工作区"
            onClick={() => {
              setSection("projects");
              setProjectId("");
              setSelected("");
              setCreating(false);
            }}
          >
            <FolderGit2 size={14} aria-hidden />
            <span className="hub-nav-text">项目</span>
            {projectCount > 0 && (
              <span className="hub-nav-badge" aria-hidden="true">
                {projectCount}
              </span>
            )}
          </button>
        </nav>
        {section === "sessions" && (
          <div className="hub-toolbar-row">
            <label className="hub-search-field">
              <Search size={14} aria-hidden />
              <input
                aria-label="搜索会话"
                data-testid="hub-session-search"
                placeholder="搜索标题或会话 ID"
                value={query}
                onChange={(e) => setQuery(e.target.value)}
              />
              {query && (
                <button
                  type="button"
                  className="hub-search-clear"
                  aria-label="清空搜索"
                  onClick={() => setQuery("")}
                >
                  <X size={13} aria-hidden />
                </button>
              )}
            </label>
            <button
              type="button"
              className="primary hub-new-button"
              aria-label="新建会话"
              onClick={() => setCreating(true)}
              disabled={!admin}
              title={admin ? "新建会话" : "需要管理员权限"}
            >
              <Plus size={15} aria-hidden />
              <span>新建</span>
            </button>
          </div>
        )}
        {section === "sessions" && (
          <div className="hub-session-controls">
            <div
              className="hub-session-filters"
              role="group"
              aria-label="会话状态筛选"
            >
              <button
                type="button"
                aria-pressed={sessionFilter === "all"}
                onClick={() => setSessionFilter("all")}
              >
                全部 <small>{sessionCount}</small>
              </button>
              <button
                type="button"
                aria-pressed={sessionFilter === "active"}
                onClick={() => setSessionFilter("active")}
              >
                运行中 <small>{activeSessionCount}</small>
              </button>
            </div>
            {sessionGroups.length > 0 && (
              <button
                type="button"
                className="hub-fold-toggle"
                aria-label={allFolded ? "全部展开会话分组" : "全部折叠会话分组"}
                onClick={() => setAllGroupsFolded(!allFolded)}
              >
                {allFolded ? "全部展开" : "全部折叠"}
              </button>
            )}
          </div>
        )}
      </div>
      {section === "sessions" && (
        <div className="hub-session-list">
          {sessionGroups.length === 0 && (
            <p className="hub-list-empty">
              {sessionFilter === "active"
                ? "当前没有运行中的会话。"
                : "没有匹配的会话。"}
            </p>
          )}
          {sessionGroups.map((group) => {
            const folded = foldedGroups.has(group.key);
            const hint =
              group.key === "hub:new" ? group.label : group.key || group.label;
            return (
              <section
                className="hub-project-group"
                key={group.key}
                aria-label={`仓库 ${group.label}`}
              >
                <div className="hub-project-header">
                  <button
                    type="button"
                    className="hub-project-heading"
                    aria-expanded={!folded}
                    aria-label={`${folded ? "展开" : "折叠"}仓库 ${group.label}`}
                    title={hint}
                    onClick={() => setGroupFolded(group.key, !folded)}
                  >
                    <ChevronDown
                      size={13}
                      className={folded ? "folded" : ""}
                      aria-hidden
                    />
                    {group.isGit ? (
                      <FolderGit2 size={14} aria-hidden />
                    ) : (
                      <Folder size={14} aria-hidden />
                    )}
                    <span className="hub-project-name">{group.label}</span>
                    {group.activeCount > 0 && (
                      <span
                        className="hub-project-active"
                        title={`${group.activeCount} 个运行中`}
                      />
                    )}
                    <span className="hub-project-count">
                      {group.items.length}
                    </span>
                  </button>
                  {group.isCatalogProject && projectIds.has(group.key) && (
                    <button
                      type="button"
                      className="hub-project-overview-link"
                      aria-label="项目概览与工作区"
                      title="项目概览与工作区"
                      onClick={() => {
                        setSection("projects");
                        setProjectId(group.key);
                        setSelected("");
                        setCreating(false);
                      }}
                    >
                      概览
                    </button>
                  )}
                </div>
                {!folded &&
                  group.items.map((v) => (
                    <SessionCard
                      key={v.id}
                      v={v}
                      selected={selected === v.id}
                      admin={admin}
                      busy={busy}
                      viewsById={viewsById}
                      forkCountByParent={forkCountByParent}
                      deviceName={deviceName}
                      onSelect={() => {
                        setSection("sessions");
                        setSelected(v.id);
                        setProjectId("");
                        setCreating(false);
                      }}
                      onStartInPlace={() => onStartInPlace(v)}
                      onStop={() => onStop(v)}
                    />
                  ))}
              </section>
            );
          })}
        </div>
      )}
      <footer className="hub-sidebar-foot">
        {admin && (
          <div className="hub-admin-actions" aria-label="管理">
            <button
              type="button"
              aria-label="设备"
              aria-haspopup="dialog"
              onClick={() => {
                setTokensOpen(false);
                setDrawer(true);
              }}
            >
              <Server size={13} aria-hidden />
              <span className="hub-nav-text">设备</span>
              <span className="hub-nav-badge" aria-hidden="true">
                {onlineDevices}/{devices.length}
              </span>
            </button>
            <button
              type="button"
              aria-label="访问令牌"
              aria-haspopup="dialog"
              onClick={() => {
                setDrawer(false);
                setTokensOpen(true);
              }}
            >
              <KeyRound size={13} aria-hidden />
              <span className="hub-nav-text">访问令牌</span>
            </button>
          </div>
        )}
        <div className="hub-status-strip" aria-label="Hub 状态">
          <button
            type="button"
            onClick={() => {
              setTokensOpen(false);
              setDrawer(true);
            }}
            disabled={!admin}
          >
            在线 Runner <strong>{onlineDevices}</strong>
          </button>
          {admin && (
            <button type="button" onClick={() => setSection("candidates")}>
              待导入 <strong>{pendingCandidates}</strong>
            </button>
          )}
          <span>
            Hub 会话 <strong>{sessionCount}</strong>
          </span>
        </div>
      </footer>
    </aside>
  );
}
