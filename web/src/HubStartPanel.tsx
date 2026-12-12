import { useState } from "react";
import { FolderOpen, Play } from "lucide-react";
import type { RunnerStartReadiness } from "./hubWorkspaceModel";
import RunnerDirectoryPicker from "./RunnerDirectoryPicker";

export type StartDevice = {
  id: string;
  name?: string;
  online?: boolean;
  status?: string;
  os?: string;
};

export type StartWorkspaceChoice = {
  value: string;
  label: string;
  detail: string;
  group: "continue" | "other";
  recommended?: boolean;
};

export type StartCandidate = {
  deviceId: string;
  present?: boolean;
  cwd?: string;
};

/** The launch card intentionally lives above the tab strip: opening a stopped
 * session should make picking a Runner the first action, not something below a
 * long transcript. */
export default function HubStartPanel({
  devices,
  target,
  onTarget,
  busy,
  unknown,
  missingPath,
  onStart,
  workspaceValue,
  workspaceChoices,
  workspacePath,
  manualWorkspace,
  onWorkspaceMode,
  onWorkspacePath,
  deviceName,
  candidates,
  readinessForDevice,
  selectedReadiness,
  nonGitWorkspace,
  onInitGit,
}: {
  devices: StartDevice[];
  target: string;
  onTarget: (value: string) => void;
  busy: boolean;
  unknown: boolean;
  missingPath: boolean;
  onStart: () => void;
  workspaceValue: string;
  workspaceChoices: StartWorkspaceChoice[];
  workspacePath: string;
  manualWorkspace: boolean;
  onWorkspaceMode: (value: string) => void;
  onWorkspacePath: (value: string) => void;
  deviceName: (id?: string) => string;
  candidates: StartCandidate[];
  readinessForDevice?: (deviceId: string) => RunnerStartReadiness;
  selectedReadiness?: RunnerStartReadiness;
  /** The selected workspace is a plain directory; snapshots are automatic but
   * a Git repository is recommended. */
  nonGitWorkspace?: boolean;
  onInitGit?: () => void;
}) {
  const [pickerOpen, setPickerOpen] = useState(false);
  const selected = devices.find((device) => device.id === target);
  const targetBlocked =
    !!selected && (selected.online === false || selected.status === "revoked");
  const checkpointOffline =
    selectedReadiness?.kind === "needs_checkpoint_offline";
  const needsAutoCheckpoint =
    selectedReadiness?.kind === "needs_checkpoint_online";
  // Starting is never implicit: an empty or unusable target must be chosen
  // again, even when the only Runner is the obvious one.
  const startHint = !target
    ? "请先选择执行 Runner，选择后才能启动。"
    : targetBlocked
      ? "所选 Runner 已离线或被撤销，请重新选择。"
      : selectedReadiness?.hint || "";
  return (
    <div className="hub-start" data-testid="hub-start-panel">
      <div className="hub-start-controls">
        <label className="hub-runner-field">
          执行 Runner
          <select
            aria-label="执行 Runner"
            value={target}
            onChange={(event) => onTarget(event.target.value)}
            disabled={busy}
          >
            <option value="">选择执行位置</option>
            {devices.map((device) => (
              <option
                key={device.id}
                value={device.id}
                disabled={
                  !device.online ||
                  device.status === "revoked" ||
                  (device.os !== "windows" && device.os !== "linux")
                }
              >
                {device.name || device.id}
                {!device.online
                  ? " · 离线"
                  : device.os !== "windows" && device.os !== "linux"
                    ? " · 暂不支持受管执行"
                    : (readinessForDevice?.(device.id)?.optionSuffix ?? "")}
              </option>
            ))}
          </select>
        </label>
        <button
          className="primary hub-start-action"
          disabled={
            busy ||
            !target ||
            targetBlocked ||
            unknown ||
            missingPath ||
            checkpointOffline
          }
          onClick={onStart}
        >
          <Play size={15} />
          {unknown
            ? "需先确认异常恢复"
            : checkpointOffline
              ? "需源 Runner 上线同步检查点"
              : needsAutoCheckpoint
                ? "保存检查点并启动"
                : "在所选 Runner 启动"}
        </button>
      </div>
      {nonGitWorkspace && onInitGit && (
        <p className="panel-hint hub-start-git-hint" role="status">
          非 Git 工作区 · 将使用目录快照
          <button type="button" onClick={onInitGit}>
            初始化 Git
          </button>
        </p>
      )}
      {startHint && !unknown && (
        <p
          className="panel-hint hub-start-hint"
          role="status"
          data-testid="hub-start-hint"
        >
          {startHint}
        </p>
      )}
      {target ? (
        <>
          <label className="sr-only">
            会话工作区
            <select
              value={workspaceValue}
              onChange={(event) => onWorkspaceMode(event.target.value)}
              disabled={busy}
            >
              {workspaceChoices.map((choice) => (
                <option key={choice.value} value={choice.value}>
                  {choice.label} · {choice.detail}
                </option>
              ))}
            </select>
          </label>
          <div className="workspace-picker">
            <div className="workspace-picker-head">
              <strong>工作区</strong>
              <span>选择 {deviceName(target)} 上代码所在的目录</span>
            </div>
            {(["continue", "other"] as const).map((group) => {
              const choices = workspaceChoices.filter(
                (choice) => choice.group === group,
              );
              if (!choices.length) return null;
              return (
                <fieldset
                  className="workspace-group"
                  key={group}
                  aria-label={
                    group === "continue" ? "继续这条会话" : "换一个目录"
                  }
                >
                  <legend>
                    {group === "continue" ? "继续这条会话" : "换一个目录"}
                  </legend>
                  {choices.map((choice) => (
                    <label
                      key={choice.value}
                      className={`workspace-option${workspaceValue === choice.value ? " selected" : ""}`}
                    >
                      <input
                        type="radio"
                        name="hub-workspace"
                        value={choice.value}
                        checked={workspaceValue === choice.value}
                        disabled={busy}
                        onChange={() => onWorkspaceMode(choice.value)}
                      />
                      <span className="workspace-option-body">
                        <span className="workspace-option-title">
                          {choice.label}
                          {choice.recommended && (
                            <em className="workspace-recommended">推荐</em>
                          )}
                        </span>
                        <code className="workspace-option-detail">
                          {choice.detail}
                        </code>
                      </span>
                    </label>
                  ))}
                </fieldset>
              );
            })}
            {manualWorkspace && (
              <label className="workspace-path">
                {deviceName(target)} 上的仓库绝对路径
                <div className="workspace-path-row">
                  <input
                    value={workspacePath}
                    onChange={(event) => onWorkspacePath(event.target.value)}
                    list="runner-workspace-paths"
                    placeholder="例如 D:\projects\repo"
                    disabled={busy}
                  />
                  <button
                    type="button"
                    className="project-browse-btn"
                    disabled={busy || !selected?.online}
                    title={
                      selected?.online
                        ? `浏览 ${deviceName(target)} 上的目录`
                        : "Runner 离线，无法浏览目录"
                    }
                    onClick={() => setPickerOpen(true)}
                  >
                    <FolderOpen size={14} aria-hidden />
                    浏览…
                  </button>
                </div>
                <datalist id="runner-workspace-paths">
                  {[
                    ...new Set(
                      candidates
                        .filter(
                          (candidate) =>
                            candidate.deviceId === target &&
                            candidate.present &&
                            candidate.cwd,
                        )
                        .map((candidate) => candidate.cwd as string),
                    ),
                  ].map((path) => (
                    <option key={path} value={path} />
                  ))}
                </datalist>
              </label>
            )}
            <p className="workspace-summary" role="status">
              {manualWorkspace && !workspacePath.trim()
                ? "请填写本地仓库路径。"
                : workspaceValue === "auto"
                  ? `将在 ${deviceName(target)} 上新建工作区。`
                  : workspaceValue === "worktree"
                    ? "将在新的独立 worktree 中运行，不携带原目录未提交修改。"
                    : `将在 ${deviceName(target)} 上使用：${
                        workspaceChoices.find(
                          (choice) => choice.value === workspaceValue,
                        )?.detail ?? ""
                      }`}
            </p>
          </div>
        </>
      ) : null}
      {pickerOpen && target && (
        <RunnerDirectoryPicker
          deviceId={target}
          deviceName={deviceName(target)}
          initialPath={workspacePath}
          onSelect={(chosen) => {
            onWorkspacePath(chosen);
            setPickerOpen(false);
          }}
          onClose={() => setPickerOpen(false)}
        />
      )}
    </div>
  );
}
