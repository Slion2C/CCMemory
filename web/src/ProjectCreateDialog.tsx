import { useState } from "react";
import { FolderPlus, X } from "lucide-react";
import { api, type DeviceInfo } from "./api";
import RunnerDirectoryPicker from "./RunnerDirectoryPicker";

/** Creates an explicit project. A project may exist without sessions or
 * workspaces; a Runner directory is an optional first workspace. */
export default function ProjectCreateDialog({
  devices,
  onClose,
  onCreated,
}: {
  devices: DeviceInfo[];
  onClose: () => void;
  onCreated: (projectId: string) => void;
}) {
  const [name, setName] = useState("");
  const [deviceId, setDeviceId] = useState(devices[0]?.id ?? "");
  const [path, setPath] = useState("");
  const [pickerOpen, setPickerOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const submit = async () => {
    if (busy) return;
    setBusy(true);
    setError("");
    try {
      const project = await api<{ id: string }>("/hub/projects", "POST", {
        name: name.trim(),
        ...(path.trim() ? { deviceId, path: path.trim() } : {}),
      });
      onCreated(project.id);
    } catch (e) {
      setError(String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="recovery-backdrop" role="presentation" onClick={() => !busy && onClose()}>
      <div
        className="recovery-dialog project-create-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="新建项目"
        onClick={(event) => event.stopPropagation()}
      >
        <header>
          <div>
            <span className="eyebrow">项目</span>
            <h3>
              <FolderPlus size={16} aria-hidden /> 新建项目
            </h3>
          </div>
          <button type="button" aria-label="关闭" onClick={onClose} disabled={busy}>
            <X size={15} aria-hidden />
          </button>
        </header>
        <div className="project-create-body">
          <label>
            项目名称
            <input
              autoFocus
              value={name}
              placeholder="例如 minigame"
              onChange={(event) => setName(event.target.value)}
            />
          </label>
          <p className="panel-hint">
            可以先创建空项目；会话和 Runner 工作区以后再加。也可以顺便登记第一段工作区。
          </p>
          <label>
            第一段工作区 Runner（可选）
            <select value={deviceId} onChange={(event) => setDeviceId(event.target.value)}>
              <option value="">不登记</option>
              {devices.map((device) => (
                <option key={device.id} value={device.id}>
                  {device.name || device.id}
                </option>
              ))}
            </select>
          </label>
          {deviceId && (
            <div className="project-create-path">
              <label>
                工作区目录（可选）
                <input
                  value={path}
                  placeholder="该 Runner 上的绝对路径"
                  onChange={(event) => setPath(event.target.value)}
                />
              </label>
              <button type="button" onClick={() => setPickerOpen(true)}>
                浏览…
              </button>
            </div>
          )}
          {error && <p className="form-error" role="alert">{error}</p>}
          <div className="project-create-actions">
            <button type="button" onClick={onClose} disabled={busy}>
              取消
            </button>
            <button type="button" className="primary" disabled={busy} onClick={() => void submit()}>
              {busy ? "创建中…" : "创建项目"}
            </button>
          </div>
        </div>
        {pickerOpen && deviceId && (
          <RunnerDirectoryPicker
            deviceId={deviceId}
            deviceName={devices.find((device) => device.id === deviceId)?.name ?? deviceId}
            initialPath={path}
            onSelect={(chosen) => {
              setPath(chosen);
              setPickerOpen(false);
            }}
            onClose={() => setPickerOpen(false)}
          />
        )}
      </div>
    </div>
  );
}
