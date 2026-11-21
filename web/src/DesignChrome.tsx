import { useEffect, useRef, useState, type RefObject } from "react";
import {
  ChevronDown,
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

function ProjectSwitch({
  value,
  options,
  onChange,
}: {
  value: string;
  options: TopbarProject[];
  onChange: (value: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  const all =
    options.find((option) => option.value === "all") ??
    ({
      value: "all",
      label: "全部项目",
      count: options.reduce((sum, option) => sum + option.count, 0),
    } satisfies TopbarProject);
  const choices = [all, ...options.filter((option) => option.value !== "all")];
  const selected = choices.find((option) => option.value === value) ?? all;

  useEffect(() => {
    if (!open) return;
    const close = (event: MouseEvent) => {
      if (
        event.target instanceof Node &&
        ref.current &&
        !ref.current.contains(event.target)
      ) {
        setOpen(false);
      }
    };
    const escape = (event: KeyboardEvent) => {
      if (event.key === "Escape") setOpen(false);
    };
    document.addEventListener("mousedown", close);
    document.addEventListener("keydown", escape);
    return () => {
      document.removeEventListener("mousedown", close);
      document.removeEventListener("keydown", escape);
    };
  }, [open]);

  return (
    <div className="topbar-project" ref={ref}>
      <button
        type="button"
        className="repo-chip repo-switch"
        aria-label="切换项目"
        aria-haspopup="listbox"
        aria-expanded={open}
        data-testid="topbar-project-switch"
        onClick={() => setOpen((current) => !current)}
      >
        <FolderOpen size={14} aria-hidden />
        <span>{selected.label}</span>
        <ChevronDown size={13} aria-hidden />
      </button>
      {open && (
        <div
          className="topbar-project-popover"
          role="listbox"
          aria-label="项目"
        >
          {choices.map((option) => (
            <button
              key={option.value}
              type="button"
              role="option"
              aria-selected={option.value === value}
              data-project-value={option.value}
              onClick={() => {
                onChange(option.value);
                setOpen(false);
              }}
            >
              <span>{option.label}</span>
              <small>{option.count}</small>
            </button>
          ))}
        </div>
      )}
    </div>
  );
}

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
      <ProjectSwitch
        value={projectValue}
        options={projectOptions}
        onChange={onProjectChange}
      />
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
