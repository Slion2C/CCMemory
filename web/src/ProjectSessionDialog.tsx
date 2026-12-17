import { useMemo, useState } from "react";
import { FolderOpen, Play, X } from "lucide-react";
import {
  api,
  resolveAgentOptions,
  type AgentInfo,
  type DeviceInfo,
} from "./api";
import type { Catalog, Project } from "./ProjectWorkspaces";
import RunnerDirectoryPicker from "./RunnerDirectoryPicker";

/** Create a session inside a project and start it in one action. The project
 * supplies the workspace choices; a manual path is registered under the
 * project by the Hub instead of spawning a second project. */
export default function ProjectSessionDialog({
  project,
  catalog,
  devices,
  agents,
  onClose,
  onCreated,
}: {
  project: Project;
  catalog: Catalog;
  devices: DeviceInfo[];
  agents: AgentInfo[];
  onClose: () => void;
  onCreated: (sessionId: string) => Promise<void>;
}) {
  const online = devices.filter((device) => device.online);
  const workspaces = useMemo(
    () =>
      Object.values(catalog.workspaces).filter(
        (workspace) => workspace.projectId === project.id,
      ),
    [catalog.workspaces, project.id],
  );
  const defaultDevice =
    online.find((device) =>
      workspaces.some((workspace) => workspace.deviceId === device.id),
    )?.id ??
    online[0]?.id ??
    "";
  const [deviceId, setDeviceId] = useState(defaultDevice);
  const [title, setTitle] = useState("新会话");
  const [agent, setAgent] = useState("claude");
  const [workspaceId, setWorkspaceId] = useState(() => {
    const preferred = project.defaults?.[defaultDevice];
    if (workspaces.some((workspace) => workspace.id === preferred))
      return preferred;
    return workspaces.find((workspace) => workspace.deviceId === defaultDevice)
      ?.id ?? "";
  });
  const [manual, setManual] = useState(false);
  const [manualPath, setManualPath] = useState("");
  const [pickerOpen, setPickerOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [createdId, setCreatedId] = useState("");
  const agentOptions = resolveAgentOptions(agents, ["claude", "codex"]);
  const deviceWorkspaces = workspaces.filter(
    (workspace) => workspace.deviceId === deviceId,
  );
  const chooseDevice = (id: string) => {
    setDeviceId(id);
    const preferred = project.defaults?.[id];
    const existing = workspaces.filter((workspace) => workspace.deviceId === id);
    const next =
      existing.find((workspace) => workspace.id === preferred)?.id ??
      existing[0]?.id ??
      "";
    setWorkspaceId(next);
    setManual(!next);
  };
  const submit = async () => {
    if (busy) return;
    if (!deviceId) {
      setError("请选择一个在线 Runner。");
      return;
    }
    if (manual && !manualPath.trim()) {
      setError("请填写工作区路径。");
      return;
    }
    if (!manual && !workspaceId) {
      setError("请选择工作区。");
      return;
    }
    setBusy(true);
    setError("");
    const id = `hub-${crypto.randomUUID()}`;
    try {
      await api("/hub/sessions", "POST", {
        id,
        title: title.trim() || "新会话",
        agent,
        projectId: project.id,
      });
      setCreatedId(id);
      await api(`/hub/sessions/${id}/commands`, "POST", {
        action: "start",
        deviceId,
        requestId: crypto.randomUUID(),
        recoveryConfirmed: false,
        workspaceMode: "existing",
        ...(manual
          ? { workspacePath: manualPath.trim() }
          : { workspaceId }),
      });
      await onCreated(id);
    } catch (e) {
      setError(String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="recovery-backdrop" role="presentation" onClick={() => !busy && onClose()}>
      <div
        className="recovery-dialog project-admin-dialog project-session-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="在项目中新建会话并运行"
        onClick={(event) => event.stopPropagation()}
      >
        <header>
          <div>
            <span className="eyebrow">{project.name}</span>
            <h3>新建会话并运行</h3>
          </div>
          <button type="button" aria-label="关闭" onClick={onClose} disabled={busy}>
            <X size={15} aria-hidden />
          </button>
        </header>
        <div className="project-admin-body">
          <label>
            标题
            <input
              autoFocus
              value={title}
              maxLength={200}
              onChange={(event) => setTitle(event.target.value)}
            />
          </label>
          <label>
            Agent
            <select value={agent} onChange={(event) => setAgent(event.target.value)}>
              {agentOptions.map((item) => (
                <option key={item.name} value={item.name}>
                  {item.display}
                </option>
              ))}
            </select>
          </label>
          <label>
            执行 Runner
            <select value={deviceId} onChange={(event) => chooseDevice(event.target.value)}>
              {online.length === 0 && <option value="">没有在线 Runner</option>}
              {online.map((device) => (
                <option key={device.id} value={device.id}>
                  {device.name || device.id}
                </option>
              ))}
            </select>
          </label>
          <label>
            工作区
            <select
              value={manual ? "manual" : workspaceId}
              onChange={(event) => {
                if (event.target.value === "manual") {
                  setManual(true);
                  setWorkspaceId("");
                } else {
                  setManual(false);
                  setWorkspaceId(event.target.value);
                }
              }}
            >
              {deviceWorkspaces.length === 0 && (
                <option value="manual">手动填写路径</option>
              )}
              {deviceWorkspaces.map((workspace) => (
                <option key={workspace.id} value={workspace.id}>
                  {workspace.path}
                </option>
              ))}
              {deviceWorkspaces.length > 0 && (
                <option value="manual">手动填写路径…</option>
              )}
            </select>
          </label>
          {manual && (
            <div className="project-create-path">
              <label>
                {devices.find((device) => device.id === deviceId)?.name || deviceId} 上的绝对路径
                <input
                  value={manualPath}
                  placeholder="例如 E:\projects\demo"
                  onChange={(event) => setManualPath(event.target.value)}
                />
              </label>
              <button type="button" onClick={() => setPickerOpen(true)} disabled={!deviceId}>
                <FolderOpen size={13} aria-hidden /> 浏览…
              </button>
            </div>
          )}
          {error && <p className="form-error" role="alert">{error}</p>}
          <div className="project-create-actions">
            {createdId && (
              <button type="button" onClick={() => void onCreated(createdId)}>
                打开已创建的会话
              </button>
            )}
            <button type="button" onClick={onClose} disabled={busy}>取消</button>
            <button
              type="button"
              className="primary"
              disabled={busy || !deviceId || (manual ? !manualPath.trim() : !workspaceId)}
              onClick={() => void submit()}
            >
              <Play size={14} aria-hidden /> {busy ? "正在启动…" : "创建并运行"}
            </button>
          </div>
        </div>
        {pickerOpen && deviceId && (
          <RunnerDirectoryPicker
            deviceId={deviceId}
            deviceName={
              devices.find((device) => device.id === deviceId)?.name || deviceId
            }
            initialPath={manualPath}
            onSelect={(chosen) => {
              setManualPath(chosen);
              setPickerOpen(false);
            }}
            onClose={() => setPickerOpen(false)}
          />
        )}
      </div>
    </div>
  );
}
