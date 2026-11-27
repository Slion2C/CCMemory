import { CloudOff, Maximize2, Minimize2, Save, Square } from "lucide-react";
import {
  states,
  type ClientPolicyState,
  type Run,
  type State,
} from "./hubWorkspaceModel";

/** A Hub session command, optionally carrying a recovery decision and the exact
 * checkpoint, run or extra payload the server expects. */
export type Act = (
  action: string,
  recovery?: boolean,
  checkpointId?: string,
  runId?: string,
  extra?: Record<string, unknown>,
) => Promise<boolean>;

/** One controller-side switch: this browser pauses Hub backups while it controls
 * a session through the live terminal. It is a preference, not a privilege, and
 * the Hub persists it in an HttpOnly cookie, so a reload keeps it. */
export function RemoteOnlyToggle({
  remoteOnly,
  state,
  error,
  onToggle,
  compact = false,
  testId,
}: {
  remoteOnly: boolean;
  state: ClientPolicyState;
  error: string;
  onToggle: () => void;
  compact?: boolean;
  testId: string;
}) {
  const status =
    state === "loading"
      ? "正在读取设置…"
      : state === "saving"
        ? "正在保存设置…"
        : state === "error"
          ? `设置未生效：${error}`
          : remoteOnly
            ? "暂停云端备份中"
            : "云端备份正常";
  return (
    <div
      className={`hub-policy-toggle${compact ? " compact" : ""}`}
      data-state={state}
    >
      <button
        type="button"
        role="switch"
        aria-checked={remoteOnly}
        aria-label="仅遥控模式（暂停云端备份）"
        data-testid={testId}
        disabled={state === "saving"}
        onClick={onToggle}
      >
        <CloudOff size={14} aria-hidden />
        <span className="hub-policy-toggle-text">仅遥控模式</span>
        <span className="hub-policy-switch" aria-hidden>
          <span />
        </span>
      </button>
      <span
        className="hub-policy-toggle-status"
        role="status"
        aria-live="polite"
      >
        {status}
      </span>
    </div>
  );
}

type Props = {
  run?: Run;
  admin: boolean;
  busy: boolean;
  live: boolean;
  pending: boolean;
  fullscreen: boolean;
  checkpointRequest?: State["checkpointRequest"];
  /** False only when the session has neither copies nor any history, i.e. the
   * Hub has nothing to snapshot yet. */
  canSaveCheckpoint: boolean;
  deviceName: (id?: string) => string;
  act: Act;
  onToggleFullscreen: () => void;
  revealStartPanel: () => void;
};

/** The run status row above the tab strip: where the session runs, the manual
 * checkpoint control, the fullscreen switch and stop/restart.
 *
 * It deliberately receives no terminal input state. The high-frequency input
 * state stays inside the tab pane, so typing never re-renders this bar. */
export default function HubRunStatusBar({
  run,
  admin,
  busy,
  live,
  pending,
  fullscreen,
  checkpointRequest,
  canSaveCheckpoint,
  deviceName,
  act,
  onToggleFullscreen,
  revealStartPanel,
}: Props) {
  const checkpointFailed = checkpointRequest?.stage === "FAILED";
  return (
    <>
      <div className="hub-session-status" aria-label="运行状态">
        <span className={`hub-run-state state-${run?.state ?? "stopped"}`}>
          {run
            ? `${deviceName(run.runtime.deviceId)} · ${states[run.state] ?? run.state}`
            : "尚未启动"}
        </span>
        <div className="hub-session-status-actions">
          {admin && (
            <button
              type="button"
              data-testid="hub-save-checkpoint"
              disabled={
                busy ||
                (!!checkpointRequest && !checkpointFailed) ||
                !canSaveCheckpoint
              }
              title={
                checkpointFailed
                  ? checkpointRequest?.detail || "上次检查点保存失败，可重试"
                  : undefined
              }
              onClick={() => void act("checkpoint")}
            >
              <Save size={14} aria-hidden />
              {checkpointFailed
                ? "重试检查点"
                : checkpointRequest
                  ? "保存中…"
                  : "保存检查点"}
            </button>
          )}
          <button
            type="button"
            className="hub-fullscreen-toggle"
            data-testid="hub-fullscreen-toggle"
            aria-pressed={fullscreen}
            onClick={() => onToggleFullscreen()}
          >
            {fullscreen ? (
              <Minimize2 size={14} aria-hidden />
            ) : (
              <Maximize2 size={14} aria-hidden />
            )}
            {fullscreen ? "退出全屏" : "全屏"}
          </button>
          {admin && (live || pending) ? (
            <button
              disabled={busy || run?.state === "stopping"}
              onClick={() => void act("stop")}
            >
              <Square size={14} aria-hidden />
              {pending ? "取消启动" : "停止运行"}
            </button>
          ) : (
            admin && (
              <button
                type="button"
                onClick={() => {
                  // A refused or stopped run still needs a visible way back:
                  // reveal the start panel before scrolling to it.
                  revealStartPanel();
                }}
              >
                {run ? "重新启动会话" : "启动会话"}
              </button>
            )
          )}
        </div>
      </div>
      {checkpointRequest && (
        <p
          className={checkpointFailed ? "banner error" : "panel-hint"}
          role={checkpointFailed ? "alert" : "status"}
          data-testid="hub-checkpoint-status"
        >
          {checkpointFailed
            ? `检查点保存失败：${checkpointRequest.detail ?? "未知原因"}`
            : checkpointRequest.detail
              ? checkpointRequest.detail
              : `已请求保存，等待 ${
                  checkpointRequest.deviceId
                    ? deviceName(checkpointRequest.deviceId)
                    : "在线 Runner"
                } 上传。`}
        </p>
      )}
    </>
  );
}
