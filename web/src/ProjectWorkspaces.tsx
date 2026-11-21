import { useState } from "react";
import { api, type DeviceInfo } from "./api";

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
export function ProjectWorkspaces({
  project,
  catalog,
  devices,
  sessions,
  admin,
  onSession,
  onChanged,
}: {
  project: Project;
  catalog: Catalog;
  devices: DeviceInfo[];
  sessions: ProjectSession[];
  admin: boolean;
  onSession: (id: string) => void;
  onChanged: () => Promise<void>;
}) {
  const [tab, setTab] = useState("workspaces"),
    [device, setDevice] = useState(""),
    [path, setPath] = useState(""),
    [error, setError] = useState(""),
    [busy, setBusy] = useState(false);
  const command = async (
    action: string,
    deviceId: string,
    workspaceId?: string,
    lineageId?: string,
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
        path: path.trim(),
      });
      await onChanged();
      if (action === "register") setPath("");
    } catch (e) {
      setError(String(e));
    } finally {
      setBusy(false);
    }
  };
  const workspaces = Object.values(catalog.workspaces).filter(
    (w) => w.projectId === project.id,
  );
  const ids = [
    ...new Set([
      ...workspaces.map((w) => w.deviceId),
      ...devices.map((d) => d.id),
    ]),
  ];
  return (
    <section className="project-overview">
      <h2>{project.name}</h2>
      <p className="panel-hint">
        同项目的会话共享仓库身份；每个 Runner 分别保存本项目的默认工作区。
      </p>
      <div className="panel-tabs">
        <button
          aria-pressed={tab === "sessions"}
          onClick={() => setTab("sessions")}
        >
          会话
        </button>
        <button
          aria-pressed={tab === "workspaces"}
          onClick={() => setTab("workspaces")}
        >
          工作区
        </button>
      </div>
      {error && (
        <p role="alert" className="banner error">
          {error}
        </p>
      )}
      {tab === "sessions" ? (
        <div className="project-sessions">
          {sessions.map((s) => (
            <button key={s.id} onClick={() => onSession(s.id)}>
              {sessionLabel(s)}
            </button>
          ))}
        </div>
      ) : (
        <>
          <p className="panel-hint">
            不推荐多个会话同时使用同一工作区，建议使用独立
            worktree。此提示不限制启动。
          </p>
          {ids.map((id) => {
            const d = devices.find((d) => d.id === id);
            return (
              <section key={id} className="project-device">
                <h3>
                  {d?.name || id}{" "}
                  <small>{d?.online ? "在线" : "离线 · 以下为上次报告"}</small>
                </h3>
                {workspaces
                  .filter((w) => w.deviceId === id)
                  .map((w) => {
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
                    return (
                      <article key={w.id} className="project-workspace">
                        <header>
                          <strong>{w.path.split(/[\\/]/).at(-1)}</strong>
                          {project.defaults[id] === w.id && (
                            <span className="lease-badge">本项目默认</span>
                          )}
                          <span>
                            {w.kind === "worktree"
                              ? "Git worktree"
                              : w.kind === "directory"
                                ? "本地目录"
                                : "Git 仓库"}
                          </span>
                        </header>
                        <code>{w.path}</code>
                        <p className="panel-hint">
                          {w.status === "pending"
                            ? "等待 Runner 核验"
                            : w.status === "failed"
                              ? w.error
                              : w.dirty
                                ? "上次报告：含本地改动或状态未知"
                                : "上次报告：干净"}{" "}
                          ·{" "}
                          {w.observedAt && !w.observedAt.startsWith("0001")
                            ? new Date(w.observedAt).toLocaleString()
                            : "尚未报告"}
                        </p>
                        <p>绑定会话：{bound.length || "无"}</p>
                        <div className="project-sessions">
                          {bound.map((s) => (
                            <button key={s.id} onClick={() => onSession(s.id)}>
                              {sessionLabel(s)}
                            </button>
                          ))}
                        </div>
                        {users.length > 0 && (
                          <p>
                            当前使用：
                            {users
                              .map(
                                ({ s, r }) =>
                                  `${sessionLabel(s)}（${r.state}）`,
                              )
                              .join("、")}
                          </p>
                        )}
                        {attempts.length > 0 && (
                          <details>
                            <summary>代码合并尝试（{attempts.length}）</summary>
                            {attempts.map(({ s, r }) => (
                              <p key={r.id}>
                                {sessionLabel(s)} ·{" "}
                                {new Date(r.integration!.at).toLocaleString()} ·{" "}
                                {r.integration!.message}
                              </p>
                            ))}
                          </details>
                        )}
                        {admin && project.defaults[id] !== w.id && (
                          <button
                            disabled={busy || w.status !== "available"}
                            onClick={() => void command("default", id, w.id)}
                          >
                            设为本项目默认工作区
                          </button>
                        )}
                      </article>
                    );
                  })}
                {!workspaces.some((w) => w.deviceId === id) && (
                  <p className="panel-hint">
                    该 Runner 尚未登记本项目的工作区。
                  </p>
                )}
                {admin && sessions.length > 0 && (
                  <details>
                    <summary>调整该 Runner 上的会话绑定</summary>
                    {sessions.map((s) => (
                      <label className="project-binding" key={s.id}>
                        {sessionLabel(s)}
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
                          {workspaces
                            .filter((w) => w.deviceId === id)
                            .map((w) => (
                              <option key={w.id} value={w.id}>
                                {w.path}
                              </option>
                            ))}
                        </select>
                      </label>
                    ))}
                  </details>
                )}
              </section>
            );
          })}
          {admin && (
            <form
              className="workspace-register"
              onSubmit={(e) => {
                e.preventDefault();
                void command("register", device);
              }}
            >
              <h3>登记已有工作区</h3>
              <label>
                Runner
                <select
                  aria-label="登记工作区 Runner"
                  value={device}
                  onChange={(e) => setDevice(e.target.value)}
                >
                  <option value="">选择 Runner</option>
                  {devices.map((d) => (
                    <option key={d.id} value={d.id}>
                      {d.name || d.id}
                    </option>
                  ))}
                </select>
              </label>
              <label>
                该 Runner 上的绝对路径
                <input
                  aria-label="登记工作区路径"
                  value={path}
                  onChange={(e) => setPath(e.target.value)}
                  placeholder="例如 E:\projects\demo"
                />
              </label>
              <button disabled={busy || !device || !path.trim()}>
                登记并等待核验
              </button>
              <p className="panel-hint">
                登记不会移动文件。创建独立 worktree
                请打开相应会话，从启动区域选择。
              </p>
            </form>
          )}
        </>
      )}
    </section>
  );
}
