import {
  CloudOff,
  Ellipsis,
  Maximize2,
  Minimize2,
  Play,
  RefreshCw,
  Save,
  Settings,
  Square,
} from "lucide-react";
import { failure } from "./hubFailure";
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

export type StartOperations = {
  /** Runner + workspace summary shown beside the run state. */
  summary: string;
  startLabel: string;
  startDisabled: boolean;
  onSettings: () => void;
  onStart: () => void;
};

type Props = {
  run?: Run;
  admin: boolean;
  busy: boolean;
  live: boolean;
  pending: boolean;
  fullscreen: boolean;
  checkpointRequest?: State["checkpointRequest"];
  syncRequest?: State["syncRequest"];
  /** False only when the session has neither copies nor any history, i.e. the
   * Hub has nothing to snapshot yet. */
  canSaveCheckpoint: boolean;
  canSync: boolean;
  deviceName: (id?: string) => string;
  act: Act;
  onToggleFullscreen: () => void;
  revealStartPanel: () => void;
  /** One entry for the progressive-disclosure tools dialog below the tabs. */
  onOpenTools: () => void;
  /** Stopped-session launch controls. They share this row so a stopped session
   * has one header line, not a separate operations bar above the status row. */
  operations?: StartOperations;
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
  syncRequest,
  canSaveCheckpoint,
  canSync,
  deviceName,
  act,
  onToggleFullscreen,
  revealStartPanel,
  onOpenTools,
  operations,
}: Props) {
  const checkpointFailed = checkpointRequest?.stage === "FAILED";
  const syncFailed = syncRequest?.stage === "FAILED";
  return (
    <>
      <div
        className="hub-session-status"
        aria-label="运行状态与会话操作"
        data-testid={operations ? "hub-ops-bar" : undefined}
      >
        <span className={`hub-run-state state-${run?.state ?? "stopped"}`}>
          {run
            ? `${deviceName(run.runtime.deviceId)} · ${states[run.state] ?? run.state}`
            : "尚未启动"}
        </span>
        {operations && (
          <span
            className="hub-operations-summary"
            data-testid="hub-ops-summary"
            title={operations.summary}
          >
            {operations.summary}
          </span>
        )}
        <div className="hub-session-status-actions">
          {operations && (
            <>
              <button
                type="button"
                data-testid="hub-ops-settings"
                onClick={operations.onSettings}
              >
                <Settings size={14} aria-hidden />
                设置
              </button>
              <button
                type="button"
                className="primary"
                data-testid="hub-ops-start"
                disabled={operations.startDisabled}
                onClick={operations.onStart}
              >
                <Play size={14} aria-hidden />
                {operations.startLabel}
              </button>
            </>
          )}
          {admin && (
            <button
              type="button"
              data-testid="hub-sync-session"
              disabled={busy || (!!syncRequest && !syncFailed) || !canSync}
              title={
                syncFailed
                  ? syncRequest?.detail || "上次同步失败，可重试"
                  : "按需从 Runner 同步最新会话历史"
              }
              onClick={() => void act("sync")}
            >
              <RefreshCw
                size={14}
                className={syncRequest && !syncFailed ? "refreshing" : undefined}
                aria-hidden
              />
              {syncFailed
                ? "重试同步"
                : syncRequest
                  ? "同步中…"
                  : "同步更新"}
            </button>
          )}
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
          <button
            type="button"
            data-testid="hub-open-tools"
            onClick={onOpenTools}
          >
            <Ellipsis size={14} aria-hidden />
            工具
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
            admin &&
            !operations && (
              <button
                type="button"
                onClick={() => {
                  // Without the merged operations row (for example while a
                  // different tab owns the state), keep a visible way back.
                  revealStartPanel();
                }}
              >
                {run ? "重新启动会话" : "启动会话"}
              </button>
            )
          )}
        </div>
      </div>
      {!live && !pending && run?.failure && (
        <p
          className="banner error"
          role="alert"
          data-testid="hub-run-failure"
        >
          启动失败：{failure(run.failure.message || run.failure.reason)}
        </p>
      )}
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
