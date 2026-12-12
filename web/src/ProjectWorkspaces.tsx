import { useState } from "react";
import {
  ArrowLeft,
  CheckCircle2,
  Clock,
  Folder,
  FolderGit2,
  FolderOpen,
  GitBranch,
  Plus,
  Server,
  AlertTriangle,
  XCircle,
} from "lucide-react";
import { api, type DeviceInfo } from "./api";
import { friendlyProjectName, states } from "./hubWorkspaceModel";
import RunnerDirectoryPicker from "./RunnerDirectoryPicker";

const activeRun = (r: { state: string }) =>
  [
    "pending",
    "starting",
    "initializing",
    "running",
    "stopping",
    "stop_unknown",
  ].includes(r.state);

export type Project = {
  id: string;
  name: string;
  repoKeys: string[];
  defaults: Record<string, string>;
};
export type Workspace = {
  id: string;
  projectId: string;
  deviceId: string;
  path: string;
  commonDir?: string;
  kind: string;
  /** True for AgentRepo-managed workspaces; their directory snapshots are automatic. */
  managed?: boolean;
  /** Bounded content probe for non-Git directories. */
  empty?: boolean;
  files?: number;
  status: string;
  error?: string;
  head?: string;
  dirty: boolean;
  observedAt: string;
};
export type Catalog = {
  projects: Record<string, Project>;
  workspaces: Record<string, Workspace>;
};
export type ProjectSession = {
  id: string;
  title: string;
  state: {
    parent?: { lineageId: string; kind?: string };
    projectId?: string;
    workspaceBindings?: Record<string, string>;
    currentRun?: string;
    runs: Record<
      string,
      {
        id: string;
        state: string;
        workspaceId?: string;
        integration?: { message: string; at: string };
        runtime: { deviceId: string };
      }
    >;
  };
};

const sessionLabel = (s: ProjectSession) =>
  s.state.parent && s.state.parent.kind !== "handoff"
    ? `分支 · ${s.title.replace(/（分支）$/, "")}`
    : s.title;

const runStateLabel = (state?: string) =>
  (state && states[state]) || state || "未运行";

const runStateTone = (state?: string) => {
  if (state === "running" || state === "initializing") return "live";
  if (state === "pending" || state === "starting" || state === "stopping")
    return "pending";
  if (state === "stop_unknown" || state === "failed") return "warn";
  return "idle";
};

function formatObservedAt(value?: string) {
  if (!value || value.startsWith("0001")) return "尚未报告";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "尚未报告";
  return date.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
}

export function ProjectWorkspaces({
  project,
  catalog,
  devices,
  sessions,
  admin,
  onSession,
  onBack,
  onChanged,
}: {
  project: Project;
  catalog: Catalog;
  devices: DeviceInfo[];
  sessions: ProjectSession[];
  admin: boolean;
  onSession: (id: string) => void;
  onBack?: () => void;
  onChanged: () => Promise<void>;
}) {
  const [tab, setTab] = useState<"workspaces" | "sessions">("workspaces");
  const [openRegisterDevice, setOpenRegisterDevice] = useState("");
  const [pickerDeviceId, setPickerDeviceId] = useState("");
  const [registerPaths, setRegisterPaths] = useState<Record<string, string>>(
    {},
  );
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const command = async (
    action: string,
    deviceId: string,
    workspaceId?: string,
    lineageId?: string,
    explicitPath?: string,
  ) => {
    setBusy(true);
    setError("");
    try {
      await api("/hub/projects/commands", "POST", {
        action,
        projectId: project.id,
        deviceId,
        workspaceId,
        lineageId,
        path: (explicitPath ?? "").trim(),
      });
      await onChanged();
      if (action === "register") {
        setRegisterPaths((prev) => ({ ...prev, [deviceId]: "" }));
        setOpenRegisterDevice("");
      }
    } catch (e) {
      setError(String(e));
    } finally {
      setBusy(false);
    }
  };

  const workspaces = Object.values(catalog.workspaces).filter(
    (w) => w.projectId === project.id,
  );
  const deviceIds = [
    ...new Set([
      ...workspaces.map((w) => w.deviceId),
      ...devices.map((d) => d.id),
    ]),
  ];
  const onlineCount = deviceIds.filter(
    (id) => devices.find((d) => d.id === id)?.online,
  ).length;
  const displayName = friendlyProjectName(project, workspaces);

  return (
    <section className="project-overview">
      <header className="project-hero">
        <div className="project-hero-top">
          <div className="project-hero-title">
            {onBack && (
              <button
                type="button"
                className="project-back"
                onClick={onBack}
                aria-label="← 返回项目列表"
              >
                <ArrowLeft size={13} aria-hidden />
                返回项目列表
              </button>
            )}
            <h2>{displayName}</h2>
          </div>
          <div className="panel-tabs project-hero-tabs">
            <button
              type="button"
              aria-pressed={tab === "workspaces"}
              onClick={() => setTab("workspaces")}
            >
              工作区 <span className="project-tab-count">{workspaces.length}</span>
            </button>
            <button
              type="button"
              aria-pressed={tab === "sessions"}
              onClick={() => setTab("sessions")}
            >
              会话 <span className="project-tab-count">{sessions.length}</span>
            </button>
          </div>
        </div>
        <p className="project-hero-meta">
          <span>
            {deviceIds.length} 台 Runner（{onlineCount} 在线）
          </span>
          <span>{workspaces.length} 个已登记工作区</span>
          <span>{sessions.length} 个会话</span>
        </p>
      </header>

      {error && (
        <p role="alert" className="banner error">
          {error}
        </p>
      )}

      {tab === "sessions" ? (
        <div className="project-session-list">
          {sessions.length === 0 ? (
            <p className="panel-hint">该项目下还没有关联会话。</p>
          ) : (
            sessions.map((s) => {
              const run = s.state.currentRun
                ? s.state.runs[s.state.currentRun]
                : undefined;
              const runnerName = run
                ? (devices.find((d) => d.id === run.runtime.deviceId)?.name ??
                  run.runtime.deviceId)
                : "";
              const tone = runStateTone(run?.state);
              return (
                <button
                  key={s.id}
                  type="button"
                  className="project-session-row"
                  onClick={() => onSession(s.id)}
                >
                  <span className="project-session-row-title">
                    {sessionLabel(s)}
                  </span>
                  <span className="project-session-row-meta">
                    {runnerName && (
                      <span className="project-session-runner">{runnerName}</span>
                    )}
                    <span className={`project-state-pill tone-${tone}`}>
                      <span className="project-state-dot" aria-hidden />
                      {runStateLabel(run?.state)}
                    </span>
                  </span>
                </button>
              );
            })
          )}
        </div>
      ) : (
        <div className="project-device-list">
          {deviceIds.map((id) => {
            const d = devices.find((item) => item.id === id);
            const deviceWorkspaces = workspaces.filter((w) => w.deviceId === id);
            const pathValue = registerPaths[id] ?? "";
            const showInlineRegister =
              admin &&
              (openRegisterDevice === id || deviceWorkspaces.length === 0);

            return (
              <section key={id} className="project-device-card">
                <header className="project-device-head">
                  <div className="project-device-title">
                    <Server size={14} aria-hidden />
                    <h3>{d?.name || id}</h3>
                    <span
                      className={`project-device-status ${d?.online ? "online" : "offline"}`}
                    >
                      <span className="project-state-dot" aria-hidden />
                      {d?.online ? "在线" : "离线 · 上次报告"}
                    </span>
                  </div>
                  {admin && deviceWorkspaces.length > 0 && (
                    <button
                      type="button"
                      className="project-inline-trigger"
                      aria-expanded={openRegisterDevice === id}
                      onClick={() =>
                        setOpenRegisterDevice((cur) => (cur === id ? "" : id))
                      }
                    >
                      <Plus size={13} aria-hidden />
                      登记目录
                    </button>
                  )}
                </header>

                {deviceWorkspaces.length > 0 ? (
                  <div className="project-workspace-list">
                    {deviceWorkspaces.map((w) => {
                      const bound = sessions.filter(
                        (s) =>
                          (s.state.workspaceBindings?.[id] ||
                            project.defaults[id]) === w.id,
                      );
                      const users = sessions.flatMap((s) =>
                        Object.values(s.state.runs)
                          .filter((r) => r.workspaceId === w.id && activeRun(r))
                          .map((r) => ({ s, r })),
                      );
                      const attempts = sessions.flatMap((s) =>
                        Object.values(s.state.runs)
                          .filter((r) => r.workspaceId === w.id && r.integration)
                          .map((r) => ({ s, r })),
                      );
                      const isDefault = project.defaults[id] === w.id;
                      const activeBySession = new Map(
                        users.map(({ s, r }) => [s.id, r.state]),
                      );
                      const KindIcon =
                        w.kind === "worktree"
                          ? GitBranch
                          : w.kind === "directory"
                            ? Folder
                            : FolderGit2;
                      const kindLabel =
                        w.kind === "worktree"
                          ? "Git worktree"
                          : w.kind === "directory"
                            ? "本地目录"
                            : "Git 仓库";

                      return (
                        <article key={w.id} className="project-workspace">
                          <header className="project-workspace-head">
                            <div className="project-workspace-identity">
                              <KindIcon size={14} aria-hidden />
                              <strong>{w.path.split(/[\\/]/).at(-1)}</strong>
                              <span className="project-kind-tag">
                                {kindLabel}
                              </span>
                              {isDefault && (
                                <span className="lease-badge lease-observed">
                                  本项目默认
                                </span>
                              )}
                            </div>
                            {admin && !isDefault && (
                              <button
                                type="button"
                                className="project-default-btn"
                                disabled={busy || w.status !== "available"}
                                onClick={() => void command("default", id, w.id)}
                              >
                                设为本项目默认工作区
                              </button>
                            )}
                          </header>

                          <div className="project-workspace-path-row">
                            <code>{w.path}</code>
                            <span
                              className={`project-health ${
                                w.status === "failed"
                                  ? "failed"
                                  : w.status === "pending"
                                    ? "pending"
                                    : w.dirty
                                      ? "dirty"
                                      : "clean"
                              }`}
                            >
                              {w.status === "failed" ? (
                                <>
                                  <XCircle size={12} aria-hidden />
                                  {w.error || "核验失败"}
                                </>
                              ) : w.status === "pending" ? (
                                <>
                                  <Clock size={12} aria-hidden />
                                  等待 Runner 核验
                                </>
                              ) : w.dirty ? (
                                <>
                                  <AlertTriangle size={12} aria-hidden />
                                  含本地改动或状态未知
                                </>
                              ) : (
                                <>
                                  <CheckCircle2 size={12} aria-hidden />
                                  工作区干净
                                </>
                              )}
                              <span className="project-observed-time">
                                · {formatObservedAt(w.observedAt)}
                              </span>
                            </span>
                          </div>

                          <div className="project-workspace-sessions">
                            <span className="project-section-label">
                              绑定会话（{bound.length}）
                            </span>
                            {bound.length > 0 ? (
                              <div className="project-sessions">
                                {bound.map((s) => {
                                  const activeState = activeBySession.get(s.id);
                                  const tone = runStateTone(activeState);
                                  return (
                                    <button
                                      key={s.id}
                                      type="button"
                                      className={`project-session-chip${activeState ? ` tone-${tone}` : ""}`}
                                      onClick={() => onSession(s.id)}
                                    >
                                      {activeState && (
                                        <span
                                          className="project-state-dot"
                                          aria-hidden
                                        />
                                      )}
                                      <span className="project-session-chip-title">
                                        {sessionLabel(s)}
                                      </span>
                                      {activeState && (
                                        <span className="project-session-chip-state">
                                          {runStateLabel(activeState)}
                                        </span>
                                      )}
                                    </button>
                                  );
                                })}
                              </div>
                            ) : (
                              <span className="panel-hint">暂无绑定会话</span>
                            )}
                          </div>

                          {users.length > 0 && (
                            <p className="project-active-users">
                              当前使用：
                              {users
                                .map(
                                  ({ s, r }) =>
                                    `${sessionLabel(s)}（${runStateLabel(r.state)}）`,
                                )
                                .join("、")}
                            </p>
                          )}

                          {attempts.length > 0 && (
                            <details className="project-workspace-details">
                              <summary>
                                代码合并尝试（{attempts.length}）
                              </summary>
                              <div className="project-attempts-list">
                                {attempts.map(({ s, r }) => (
                                  <p key={r.id}>
                                    <strong>{sessionLabel(s)}</strong> ·{" "}
                                    {formatObservedAt(r.integration!.at)} ·{" "}
                                    {r.integration!.message}
                                  </p>
                                ))}
                              </div>
                            </details>
                          )}
                        </article>
                      );
                    })}
                  </div>
                ) : (
                  <p className="project-device-empty">
                    尚未登记本项目目录。输入该 Runner 上的仓库路径即可纳入管理（仅登记，不移动文件）。
                  </p>
                )}

                {showInlineRegister && (
                  <form
                    className="project-inline-register"
                    onSubmit={(e) => {
                      e.preventDefault();
                      void command("register", id, undefined, undefined, pathValue);
                    }}
                  >
                    <input
                      aria-label={`${d?.name || id} 登记工作区路径`}
                      value={pathValue}
                      onChange={(e) =>
                        setRegisterPaths((prev) => ({
                          ...prev,
                          [id]: e.target.value,
                        }))
                      }
                      placeholder={`输入 ${d?.name || id} 上的绝对路径，例如 E:\\projects\\demo`}
                      disabled={busy}
                    />
                    <button
                      type="button"
                      className="project-browse-btn"
                      disabled={busy || !d?.online}
                      title={
                        d?.online
                          ? `浏览 ${d?.name || id} 上的目录`
                          : "Runner 离线，无法浏览目录"
                      }
                      onClick={() => setPickerDeviceId(id)}
                    >
                      <FolderOpen size={14} aria-hidden />
                      浏览…
                    </button>
                    <button
                      type="submit"
                      className="primary"
                      disabled={busy || !pathValue.trim()}
                    >
                      登记并核验
                    </button>
                  </form>
                )}

                {admin && sessions.length > 0 && deviceWorkspaces.length > 0 && (
                  <details className="project-binding-details">
                    <summary>调整该 Runner 上的会话绑定</summary>
                    <div className="project-binding-grid">
                      {sessions.map((s) => (
                        <label className="project-binding" key={s.id}>
                          <span className="project-binding-name">
                            {sessionLabel(s)}
                          </span>
                          <select
                            aria-label={`${s.title} 在 ${d?.name || id} 的工作区`}
                            value={s.state.workspaceBindings?.[id] || ""}
                            disabled={
                              busy || Object.values(s.state.runs).some(activeRun)
                            }
                            onChange={(e) =>
                              void command("bind", id, e.target.value, s.id)
                            }
                          >
                            <option value="">沿用本项目默认</option>
                            {deviceWorkspaces.map((w) => (
                              <option key={w.id} value={w.id}>
                                {w.path}
                              </option>
                            ))}
                          </select>
                        </label>
                      ))}
                    </div>
                  </details>
                )}
              </section>
            );
          })}
        </div>
      )}
      {pickerDeviceId && (
        <RunnerDirectoryPicker
          deviceId={pickerDeviceId}
          deviceName={
            devices.find((d) => d.id === pickerDeviceId)?.name || pickerDeviceId
          }
          initialPath={registerPaths[pickerDeviceId] ?? ""}
          onSelect={(chosen) => {
            setRegisterPaths((prev) => ({
              ...prev,
              [pickerDeviceId]: chosen,
            }));
            setPickerDeviceId("");
          }}
          onClose={() => setPickerDeviceId("")}
        />
      )}
    </section>
  );
}
