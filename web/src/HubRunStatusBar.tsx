import { useEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import {
  Check,
  ChevronDown,
  CloudOff,
  MoreHorizontal,
  Play,
  RefreshCw,
  Save,
  Settings,
  Square,
  Wrench,
} from "lucide-react";
import { failure } from "./hubFailure";
import type { TerminalInputState } from "./LiveTerminal";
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
  /** Current picker target and the quick Runner switcher beside 启动会话. */
  target: string;
  runnerOptions: Array<{
    id: string;
    name: string;
    detail: string;
    disabled?: boolean;
    title?: string;
  }>;
  onTarget: (id: string) => void;
};

/** Write permission for the live terminal. The Hub terminal acquires input by
 * default; when another window holds the writer lease this row is the takeover
 * affordance (the worker only moves the lease on an explicit preempt). */
function TerminalAccess({
  state,
  onRequest,
}: {
  state: TerminalInputState;
  onRequest?: () => void;
}) {
  if (state.connection !== "connected") {
    return (
      <span
        className="hub-input-access pending"
        data-testid="hub-input-access"
        role="status"
      >
        {state.connection === "connecting"
          ? "终端连接中…"
          : "终端断开，重连中…"}
      </span>
    );
  }
  if (state.modePending) {
    return (
      <span
        className="hub-input-access pending"
        data-testid="hub-input-access"
        role="status"
      >
        获取输入中…
      </span>
    );
  }
  if (state.writable && state.writer) {
    return (
      <span
        className="hub-input-access writable"
        data-testid="hub-input-access"
        role="status"
      >
        网页可输入
      </span>
    );
  }
  return (
    <button
      type="button"
      className="hub-input-access readonly"
      data-testid="hub-input-access"
      disabled={!onRequest}
      title={state.reason || "点击尝试获取输入权，必要时会询问是否抢占"}
      onClick={onRequest}
    >
      {state.writable ? "另一窗口输入中 · 抢占" : "只读 · 抢占输入"}
    </button>
  );
}

type Props = {
  run?: Run;
  admin: boolean;
  busy: boolean;
  live: boolean;
  pending: boolean;
  /** Live terminal write permission; present only while a terminal exists. */
  inputState?: TerminalInputState;
  /** Ask for input; when read-only this attempts a confirmed preempt. */
  onRequestInput?: () => void;
  checkpointRequest?: State["checkpointRequest"];
  syncRequest?: State["syncRequest"];
  /** False only when the session has neither copies nor any history, i.e. the
   * Hub has nothing to snapshot yet. */
  canSaveCheckpoint: boolean;
  canSync: boolean;
  deviceName: (id?: string) => string;
  act: Act;
  revealStartPanel: () => void;
  /** One entry for the progressive-disclosure tools dialog below the tabs. */
  onOpenTools: () => void;
  /** Stopped-session launch controls. They share this row so a stopped session
   * has one header line, not a separate operations bar above the status row. */
  operations?: StartOperations;
  /** Active one-click "checkpoint then start" status banner, when running. */
  autoStartMessage?: string;
  onCancelAutoStart?: () => void;
  /** Quick recovery action when a run failed with checkpoint_lag and an online
   * source Runner can capture the missing checkpoint. */
  onCheckpointAndRetry?: () => void;
};

/** The session header status cluster above the tab strip.
 *
 * Hierarchy over inventory: one status line (Runner · state · write permission
 * · next-launch target) and one visible primary action. Maintenance controls
 * (sync, checkpoint, tools, settings) live behind the ⋯ menu so the row stays
 * quiet and does not wrap into a wall of equal-weight buttons. */
export default function HubRunStatusBar({
  run,
  admin,
  busy,
  live,
  pending,
  inputState,
  onRequestInput,
  checkpointRequest,
  syncRequest,
  canSaveCheckpoint,
  canSync,
  deviceName,
  act,
  revealStartPanel,
  onOpenTools,
  operations,
  autoStartMessage,
  onCancelAutoStart,
  onCheckpointAndRetry,
}: Props) {
  const [openMenu, setOpenMenu] = useState<"runner" | "more" | null>(null);
  // The menus portal to body and use fixed coordinates: the session content
  // area can be shorter than the open menu and would otherwise clip it.
  const [anchor, setAnchor] = useState<{
    right: number;
    top?: number;
    bottom?: number;
  } | null>(null);
  const runnerMenuRef = useRef<HTMLDivElement>(null);
  const moreMenuRef = useRef<HTMLDivElement>(null);
  const menuRef = useRef<HTMLDivElement>(null);
  const checkpointFailed = checkpointRequest?.stage === "FAILED";
  const syncFailed = syncRequest?.stage === "FAILED";
  // The quick switcher only exists with the start controls; close it when they
  // disappear (the session started or another tab owns the state).
  useEffect(() => {
    if (operations) return;
    setOpenMenu((menu) => (menu === "runner" ? null : menu));
  }, [operations]);
  useEffect(() => {
    if (!openMenu) return;
    const trigger =
      openMenu === "runner" ? runnerMenuRef.current : moreMenuRef.current;
    const onPointerDown = (event: MouseEvent) => {
      const target = event.target as Node;
      // The trigger must stay "inside": its own click handler toggles closed
      // after this mousedown.
      if (menuRef.current?.contains(target) || trigger?.contains(target)) {
        return;
      }
      setOpenMenu(null);
    };
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") setOpenMenu(null);
    };
    const onReposition = () => setOpenMenu(null);
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    window.addEventListener("scroll", onReposition, true);
    window.addEventListener("resize", onReposition);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("scroll", onReposition, true);
      window.removeEventListener("resize", onReposition);
    };
  }, [openMenu]);
  const anchorFor = (element: HTMLElement) => {
    const rect = element.getBoundingClientRect();
    const right = Math.max(8, window.innerWidth - rect.right);
    const placeAbove =
      window.innerHeight - rect.bottom < 260 && rect.top > 320;
    return placeAbove
      ? { right, bottom: window.innerHeight - rect.top + 6 }
      : { right, top: rect.bottom + 6 };
  };
  const toggleRunnerMenu = () => {
    if (openMenu === "runner") {
      setOpenMenu(null);
      return;
    }
    if (!runnerMenuRef.current) return;
    setAnchor(anchorFor(runnerMenuRef.current));
    setOpenMenu("runner");
  };
  const toggleMoreMenu = () => {
    if (openMenu === "more") {
      setOpenMenu(null);
      return;
    }
    if (!moreMenuRef.current) return;
    setAnchor(anchorFor(moreMenuRef.current));
    setOpenMenu("more");
  };
  const closeAnd = (action: () => void) => {
    setOpenMenu(null);
    action();
  };
  // Notices are full-width rows below the merged header; render the wrapper
  // only when one exists so an empty flex line never adds height.
  const hasNotices =
    !!autoStartMessage ||
    (!live && !pending && !!run?.failure) ||
    !!checkpointRequest;
  return (
    <>
      <div
        className="hub-session-status"
        aria-label="运行状态与会话操作"
        data-testid={operations ? "hub-ops-bar" : undefined}
      >
        <div className="hub-status-line">
          <span className={`hub-run-state state-${run?.state ?? "stopped"}`}>
            <span className="hub-run-dot" aria-hidden />
            {run
              ? `${deviceName(run.runtime.deviceId)} · ${states[run.state] ?? run.state}`
              : "尚未启动"}
          </span>
          {inputState && (
            <TerminalAccess state={inputState} onRequest={onRequestInput} />
          )}
          {operations && (
            <span
              className="hub-operations-summary"
              data-testid="hub-ops-summary"
              title={operations.summary}
            >
              {operations.summary}
            </span>
          )}
        </div>
        <div className="hub-session-status-actions">
          {admin && (live || pending) ? (
            <button
              type="button"
              className="hub-primary-action"
              disabled={busy || run?.state === "stopping"}
              onClick={() => void act("stop")}
            >
              <Square size={14} aria-hidden />
              {pending ? "取消启动" : "停止运行"}
            </button>
          ) : operations ? (
            <div className="hub-start-split" ref={runnerMenuRef}>
              <button
                type="button"
                className="primary hub-start-main"
                data-testid="hub-ops-start"
                disabled={operations.startDisabled}
                onClick={operations.onStart}
              >
                <Play size={14} aria-hidden />
                {operations.startLabel}
              </button>
              <button
                type="button"
                className="primary hub-start-caret"
                data-testid="hub-start-menu-toggle"
                aria-label="选择目标 Runner"
                aria-haspopup="listbox"
                aria-expanded={openMenu === "runner"}
                disabled={busy}
                onClick={toggleRunnerMenu}
              >
                <ChevronDown size={14} aria-hidden />
              </button>
            </div>
          ) : (
            admin && (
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
          <div className="hub-more" ref={moreMenuRef}>
            <button
              type="button"
              className="hub-more-toggle"
              data-testid="hub-more-actions"
              aria-label="更多操作"
              aria-haspopup="menu"
              aria-expanded={openMenu === "more"}
              disabled={busy}
              onClick={toggleMoreMenu}
            >
              <MoreHorizontal size={16} aria-hidden />
              {(syncFailed || checkpointFailed) && (
                <span className="hub-more-alert" aria-hidden />
              )}
            </button>
          </div>
        </div>
      </div>
      {openMenu === "runner" &&
        anchor &&
        createPortal(
          <div
            ref={menuRef}
            className="hub-popover hub-start-menu"
            role="listbox"
            aria-label="选择目标 Runner"
            data-testid="hub-start-menu"
            style={anchor}
          >
            {operations &&
              operations.runnerOptions.map((option) => {
                const selected = option.id === operations.target;
                return (
                  <button
                    key={option.id}
                    type="button"
                    role="option"
                    aria-selected={selected}
                    disabled={option.disabled}
                    title={option.title}
                    onClick={() => {
                      setOpenMenu(null);
                      operations.onTarget(option.id);
                    }}
                  >
                    <span className="hub-start-menu-check">
                      {selected && <Check size={13} aria-hidden />}
                    </span>
                    <span className="hub-start-menu-name">{option.name}</span>
                    {option.detail && (
                      <small className="hub-start-menu-detail">
                        {option.detail}
                      </small>
                    )}
                  </button>
                );
              })}
          </div>,
          document.body,
        )}
      {openMenu === "more" &&
        anchor &&
        createPortal(
          <div
            ref={menuRef}
            className="hub-popover hub-more-menu"
            role="menu"
            aria-label="更多操作"
            data-testid="hub-more-menu"
            style={anchor}
          >
            {operations && (
              <button
                type="button"
                role="menuitem"
                data-testid="hub-ops-settings"
                onClick={() => closeAnd(operations.onSettings)}
              >
                <Settings size={14} aria-hidden />
                <span className="hub-more-label">启动设置</span>
              </button>
            )}
            {admin && (
              <button
                type="button"
                role="menuitem"
                data-testid="hub-sync-session"
                disabled={busy || (!!syncRequest && !syncFailed) || !canSync}
                title={
                  syncFailed
                    ? syncRequest?.detail || "上次同步失败，可重试"
                    : "按需从 Runner 同步最新会话历史"
                }
                onClick={() => closeAnd(() => void act("sync"))}
              >
                <RefreshCw
                  size={14}
                  className={
                    syncRequest && !syncFailed ? "refreshing" : undefined
                  }
                  aria-hidden
                />
                <span className="hub-more-label">
                  {syncFailed
                    ? "重试同步"
                    : syncRequest
                      ? "同步中…"
                      : "同步更新"}
                  {syncFailed && syncRequest?.detail && (
                    <small>{syncRequest.detail}</small>
                  )}
                </span>
              </button>
            )}
            {admin && (
              <button
                type="button"
                role="menuitem"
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
                onClick={() => closeAnd(() => void act("checkpoint"))}
              >
                <Save size={14} aria-hidden />
                <span className="hub-more-label">
                  {checkpointFailed
                    ? "重试检查点"
                    : checkpointRequest
                      ? "保存中…"
                      : "保存检查点"}
                  {checkpointFailed && checkpointRequest?.detail && (
                    <small>{checkpointRequest.detail}</small>
                  )}
                </span>
              </button>
            )}
            <button
              type="button"
              role="menuitem"
              data-testid="hub-open-tools"
              onClick={() => closeAnd(onOpenTools)}
            >
              <Wrench size={14} aria-hidden />
              <span className="hub-more-label">会话工具</span>
            </button>
          </div>,
          document.body,
        )}
      {hasNotices && (
        <div className="hub-session-notices">
          {autoStartMessage && (
            <div
              className="hub-autostart-banner"
              role="status"
              data-testid="hub-autostart-status"
            >
              <span>{autoStartMessage}</span>
              {onCancelAutoStart && (
                <button type="button" onClick={onCancelAutoStart}>
                  取消自动启动
                </button>
              )}
            </div>
          )}
          {!live && !pending && run?.failure && (
            <div
              className="banner error hub-run-failure-row"
              role="alert"
              data-testid="hub-run-failure"
            >
              <span>
                启动失败：{failure(run.failure.message || run.failure.reason)}
              </span>
              {onCheckpointAndRetry && (
                <button
                  type="button"
                  disabled={busy}
                  onClick={onCheckpointAndRetry}
                >
                  保存检查点并重试
                </button>
              )}
            </div>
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
        </div>
      )}
    </>
  );
}
