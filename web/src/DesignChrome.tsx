import type { RefObject } from "react";
import {
  FolderOpen,
  Laptop,
  Plus,
  RefreshCw,
  Terminal,
  UserRound,
} from "lucide-react";

type TopbarProject = {
  value: string;
  label: string;
  count: number;
};

type TopbarProps = {
  projectValue: string;
  projectOptions: TopbarProject[];
  onProjectChange: (value: string) => void;
  host: string;
  busy: boolean;
  navExpanded: boolean;
  navToggleRef: RefObject<HTMLButtonElement | null>;
  onToggleNav: () => void;
  onRefresh: () => void;
  onNew: () => void;
  hubState: "stopped" | "starting" | "running" | "stopping" | "failed";
  onOpenHubLauncher: () => void;
};

function hubStateLabel(state: TopbarProps["hubState"]): string {
  switch (state) {
    case "starting":
      return "Hub 启动中…";
    case "running":
      return "Hub 运行中";
    case "stopping":
      return "Hub 停止中…";
    case "failed":
      return "Hub 启动失败";
    default:
      return "启动 Hub";
  }
}

/** Local workbench chrome from the Obsidian workbench screen. */
export function WorkbenchTopbar({
  projectValue,
  projectOptions,
  onProjectChange,
  host,
  busy,
  navExpanded,
  navToggleRef,
  onToggleNav,
  onRefresh,
  onNew,
  hubState,
  onOpenHubLauncher,
}: TopbarProps) {
  return (
    <header className="app-topbar obsidian-top">
      <button
        type="button"
        className="icon-button"
        ref={navToggleRef}
        aria-label="切换会话导航"
        aria-expanded={navExpanded}
        data-testid="sidebar-toggle"
        onClick={onToggleNav}
      >
        <Terminal size={16} aria-hidden />
      </button>
      <div className="brand">
        <strong>AgentRepo</strong>
      </div>
      <div className="env-switch" aria-label="工作环境">
        <span className="env-current">
          <Laptop size={13} aria-hidden />
          本机 Local
          <small>({host})</small>
        </span>
        <button
          type="button"
          className={`env-hub state-${hubState}`}
          data-testid="hub-launcher-open"
          aria-haspopup="dialog"
          onClick={onOpenHubLauncher}
        >
          {hubState === "running" && <span className="live-dot" aria-hidden />}
          {hubStateLabel(hubState)}
        </button>
      </div>
      <label className="repo-chip repo-switch">
        <FolderOpen size={14} aria-hidden />
        <select
          aria-label="切换项目"
          value={projectValue}
          onChange={(event) => onProjectChange(event.target.value)}
        >
          <option value="all">全部项目</option>
          {projectOptions.map((option) => (
            <option key={option.value} value={option.value}>
              {option.label} ({option.count})
            </option>
          ))}
        </select>
      </label>
      <div className="topbar-cluster runner-chip">
        <span className="live-dot" />
        <span>本机守护进程</span>
        <strong>{host}</strong>
        <em>免登录单用户</em>
      </div>
      <div className="topbar-actions">
        <button
          className="primary"
          onClick={onNew}
          aria-label="新建会话"
          data-testid="new-session-open"
        >
          <Plus size={15} aria-hidden />
          新建会话
        </button>
        <button
          type="button"
          className="icon-button"
          disabled={busy}
          onClick={onRefresh}
          aria-label="刷新会话"
          title="重新扫描本机目录"
        >
          <RefreshCw
            size={16}
            className={busy ? "refreshing" : ""}
            aria-hidden
          />
        </button>
        <span className="avatar" aria-hidden>
          <UserRound size={16} />
        </span>
      </div>
    </header>
  );
}
