import { useEffect, useRef, useState } from "react";
import {
  ChevronDown,
  Folder,
  FolderGit2,
  MessageSquare,
  Monitor,
  MoreHorizontal,
  PanelLeft,
  Play,
  Plus,
  Square,
} from "lucide-react";
import { agentName, type DeviceInfo } from "./api";
import {
  leaseMode,
  parentKindLabel,
  sessionTitle,
  states,
  type Lease,
  type View,
} from "./hubWorkspaceModel";

/** Lease responsibility badge: observed updates vs managed execution. Text
 * always states the mode and holder, so color is never the only signal. */
function LeaseBadge({ lease, holder }: { lease?: Lease; holder?: string }) {
  const mode = leaseMode(lease);
  return (
    <span className={`lease-badge lease-${mode}`}>
      <span className="lease-dot" aria-hidden />
      {mode === "managed"
        ? "执行租约"
        : mode === "observed"
          ? "观察租约"
          : "无有效租约"}
      {holder && mode !== "none" ? ` · ${holder}` : ""}
    </span>
  );
}

type Props = {
  viewGroups: Map<string, { label: string; items: View[] }>;
  viewsById: ReadonlyMap<string, View>;
  forkCountByParent: ReadonlyMap<string, number>;
  projectIds: ReadonlySet<string>;
  sessionCount: number;
  onlineDevices: number;
  pendingCandidates: number;
  devices: DeviceInfo[];
  section: "sessions" | "candidates" | "projects";
  selected: string;
  admin: boolean;
  busy: boolean;
  query: string;
  collapsed: Set<string>;
  setQuery: (value: string) => void;
  setCollapsed: (update: (previous: Set<string>) => Set<string>) => void;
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
        <strong>{sessionTitle(v)}</strong>
        {!!v.branches?.length && (
          <small>{v.branches.length} 个检查点分支待处理</small>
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
          <small>原会话 · {forkCountByParent.get(v.id)} 个分支</small>
        ) : null}
        <LeaseBadge
          lease={v.state.lease}
          holder={deviceName(v.state.lease?.runtime.deviceId)}
        />
        <small>
          {agentName(v.agent)} ·{" "}
          {states[v.state.runs[v.state.currentRun ?? ""]?.state] ?? "未运行"}
        </small>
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
  viewGroups,
  viewsById,
  forkCountByParent,
  projectIds,
  sessionCount,
  onlineDevices,
  pendingCandidates,
  devices,
  section,
  selected,
  admin,
  busy,
  query,
  collapsed,
  setQuery,
  setCollapsed,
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
  return (
      <aside className="hub-sidebar">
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
        <nav aria-label="Hub 导航">
          <div className="hub-nav-group">
            <p className="hub-nav-label">会话</p>
            <button
              className={section === "sessions" ? "selected" : ""}
              aria-current={section === "sessions" ? "page" : undefined}
              aria-label="全部会话"
              onClick={() => {
                setSection("sessions");
                setSelected("");
                setProjectId("");
                setCreating(false);
              }}
            >
              <MessageSquare size={17} />
              <span className="hub-nav-text">全部会话</span>
              <span className="hub-nav-badge" aria-hidden="true">
                {sessionCount}
              </span>
            </button>
            {admin && (
              <button
                className={section === "candidates" ? "selected" : ""}
                aria-current={section === "candidates" ? "page" : undefined}
                aria-label="Runner 本地会话"
                onClick={() => {
                  setSection("candidates");
                  setSelected("");
                  setProjectId("");
                  setCreating(false);
                }}
              >
                <Monitor size={17} />
                <span className="hub-nav-text">Runner 本地会话</span>
                <span className="hub-nav-badge" aria-hidden="true">
                  {pendingCandidates}
                </span>
              </button>
            )}
          </div>
          <div className="hub-nav-group">
            <p className="hub-nav-label">项目</p>
            <button
              className={section === "projects" ? "selected" : ""}
              aria-current={section === "projects" ? "page" : undefined}
              aria-label="项目与工作区"
              onClick={() => {
                setSection("projects");
                setProjectId("");
                setSelected("");
                setCreating(false);
              }}
            >
              <FolderGit2 size={17} />
              <span className="hub-nav-text">项目与工作区</span>
            </button>
          </div>
          {admin && (
            <div className="hub-nav-group">
              <p className="hub-nav-label">管理</p>
              <button
                aria-label="设备"
                aria-haspopup="dialog"
                onClick={() => {
                  setTokensOpen(false);
                  setDrawer(true);
                }}
              >
                <span className="hub-nav-text">设备</span>
                <span className="hub-nav-badge" aria-hidden="true">
                  {onlineDevices}/{devices.length}
                </span>
              </button>
              <button
                aria-label="访问令牌"
                aria-haspopup="dialog"
                onClick={() => {
                  setDrawer(false);
                  setTokensOpen(true);
                }}
              >
                <span className="hub-nav-text">访问令牌</span>
              </button>
            </div>
          )}
        </nav>
        {section === "sessions" && (
          <>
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
            <div className="hub-list-head">
              <button
                className="primary"
                onClick={() => setCreating(true)}
                disabled={!admin}
                title={admin ? undefined : "需要管理员权限"}
              >
                <Plus size={16} />
                新建会话
              </button>
            </div>
            <input
              aria-label="搜索会话"
              data-testid="hub-session-search"
              placeholder="搜索标题或会话 ID"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
            />
            <div className="hub-session-list">
              {viewGroups.size === 0 && (
                <p className="hub-list-empty">没有匹配的会话。</p>
              )}
              {[...viewGroups.entries()].map(([key, { label, items }]) => {
                const folded = !query && collapsed.has(key);
                const hint = key === "hub:new" ? label : key || label;
                const git = key.startsWith("git:");
                return (
                  <section
                    className="hub-project-group"
                    key={key}
                    aria-label={`仓库 ${label}`}
                  >
                    <button
                      type="button"
                      className="hub-project-heading"
                      aria-expanded={!folded}
                      aria-label={`${folded ? "展开" : "折叠"}仓库 ${label}`}
                      title={hint}
                      onClick={() =>
                        setCollapsed((previous) => {
                          const next = new Set(previous);
                          if (next.has(key)) next.delete(key);
                          else next.add(key);
                          return next;
                        })
                      }
                    >
                      <ChevronDown
                        size={13}
                        className={folded ? "folded" : ""}
                        aria-hidden
                      />
                      {git ? (
                        <FolderGit2 size={14} aria-hidden />
                      ) : (
                        <Folder size={14} aria-hidden />
                      )}
                      <span className="hub-project-name">{label}</span>
                      <span className="hub-project-count">{items.length}</span>
                    </button>
                    {projectIds.has(key) && (
                      <button
                        className="hub-project-overview-link"
                        onClick={() => {
                          setSection("projects");
                          setProjectId(key);
                          setSelected("");
                          setCreating(false);
                        }}
                      >
                        项目概览与工作区
                      </button>
                    )}
                    {!folded &&
                      items.map((v) => (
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
          </>
        )}
      </aside>
  );
}
