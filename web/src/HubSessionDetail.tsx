import { useEffect, useState } from "react";
import { SquareTerminal, X } from "lucide-react";
import { agentName, type AgentInfo, type DeviceInfo } from "./api";
import HubConversation from "./HubConversation";
import HubRunStatusBar, { type Act } from "./HubRunStatusBar";
import HubSessionHistory from "./HubSessionHistory";
import HubSessionOperations, { HubSessionTools } from "./HubSessionOperations";
import LiveTerminal, {
  type TerminalInputApi,
  type TerminalInputState,
} from "./LiveTerminal";
import type {
  PendingHubMessage,
  PendingMessagesUpdate,
} from "./hubPendingMessages";
import type { Catalog } from "./ProjectWorkspaces";
import {
  connectOnlyState,
  parentKindLabel,
  sessionTitle,
  type Candidate,
  type ClientPolicyState,
  type Lease,
  type Run,
  type View,
  type WorkspaceChoice,
} from "./hubWorkspaceModel";

type Tab = "conversation" | "terminal" | "history";

type SessionTabsProps = {
  view: View;
  run?: Run;
  live: boolean;
  pending: boolean;
  connectOnly: boolean;
  tab: Tab;
  setTab: (tab: Tab) => void;
  pendingMessages: PendingHubMessage[];
  updatePendingMessages: (update: PendingMessagesUpdate) => void;
  onStart: () => void | Promise<unknown>;
};

/** The conversation/terminal/history tab strip. It owns the live terminal input
 * state, so a high-frequency input-state update re-renders only this pane and
 * never the workspace container or its catalog column. */
function SessionTabs({
  view,
  run,
  live,
  pending,
  connectOnly,
  tab,
  setTab,
  pendingMessages,
  updatePendingMessages,
  onStart,
}: SessionTabsProps) {
  const terminalLive = !!run && ["running", "initializing"].includes(run.state);
  const terminalIdle = tab === "terminal" && !terminalLive;
  const [terminalInputApi, setTerminalInputApi] =
    useState<TerminalInputApi | null>(null);
  const [terminalInputState, setTerminalInputState] =
    useState<TerminalInputState>({
      connection: "connecting",
      writable: false,
      writer: false,
      reason: "",
      modePending: false,
    });
  useEffect(() => {
    if (terminalLive) return;
    setTerminalInputApi(null);
    setTerminalInputState({
      connection: "connecting",
      writable: false,
      writer: false,
      reason: "",
      modePending: false,
    });
  }, [terminalLive]);
  return (
    <>
      <div className="panel-tabs">
        <button
          aria-pressed={tab === "conversation"}
          onClick={() => setTab("conversation")}
        >
          对话
        </button>
        <button
          aria-pressed={tab === "terminal"}
          onClick={() => setTab("terminal")}
        >
          终端
        </button>
        <button
          aria-pressed={tab === "history"}
          onClick={() => setTab("history")}
        >
          历史
        </button>
      </div>
      <div className={`hub-tab-panel${terminalIdle ? " compact" : ""}`}>
        {terminalLive && run && (
          <div
            className={
              tab === "terminal"
                ? "hub-terminal-live"
                : "hub-terminal-background"
            }
            aria-hidden={tab !== "terminal"}
          >
            <LiveTerminal
              // The session identity + run id stay fixed across
              // initializing → running; keying on run.state would tear
              // down the WebSocket and xterm buffer mid-launch.
              key={`${view.id}:${run.id}`}
              launchId={run.id}
              remotePath={`/api/hub/executions/${encodeURIComponent(view.id)}/terminal`}
              hidden={tab !== "terminal"}
              onInputApi={setTerminalInputApi}
              onInputState={setTerminalInputState}
            />
          </div>
        )}
        {tab === "conversation" ? (
          <HubConversation
            key={view.id}
            id={view.id}
            count={view.state.historyHead.recordCount}
            running={!!live || !!pending}
            runId={run?.id}
            agentLabel={agentName(view.agent)}
            connectOnly={connectOnly}
            inputState={terminalInputState}
            inputApi={terminalInputApi}
            onOpenTerminal={() => setTab("terminal")}
            onStart={onStart}
            pending={pendingMessages}
            onPendingChange={updatePendingMessages}
          />
        ) : tab === "history" ? (
          <section
            className="hub-history-panel"
            aria-label="历史"
            data-testid="hub-history-panel"
          >
            <HubSessionHistory
              id={view.id}
              count={view.state.historyHead.recordCount}
            />
          </section>
        ) : !terminalLive ? (
          <div className="hub-terminal-empty">
            <strong>终端尚未启动</strong>
          </div>
        ) : null}
      </div>
    </>
  );
}

type Props = {
  v: View;
  viewsById: ReadonlyMap<string, View>;
  admin: boolean;
  devices: DeviceInfo[];
  candidates: Candidate[];
  catalog: Catalog;
  /** Backend catalogue Agents, forwarded to the handoff target selector. */
  agents?: AgentInfo[];
  run?: Run;
  lease?: Lease;
  live: boolean;
  pending: boolean;
  unknown: boolean;
  busy: boolean;
  target: string;
  workspaceValue: string;
  workspaceChoices: WorkspaceChoice[];
  workspacePath: string;
  manualWorkspace: boolean;
  missingPath: boolean;
  effectiveTarget: string;
  deviceName: (id?: string) => string;
  remoteOnly: boolean;
  policyState: ClientPolicyState;
  policyError: string;
  toggleRemoteOnly: () => void;
  fullscreen: boolean;
  onToggleFullscreen: () => void;
  revealStartPanel: () => void;
  remove: () => void;
  act: Act;
  setSelected: (id: string) => void;
  setCreating: (creating: boolean) => void;
  setError: (message: string) => void;
  setRecoveryOpen: (open: boolean) => void;
  setConfirm: (confirm: boolean) => void;
  setTarget: (id: string) => void;
  setWorkspaceMode: (mode: string) => void;
  setWorkspacePath: (path: string) => void;
  pendingMessages: PendingHubMessage[];
  updatePendingMessages: (update: PendingMessagesUpdate) => void;
  settingsOpen: boolean;
  onOpenSettings: () => void;
  onCloseSettings: () => void;
};

/**
 * One Hub session detail body: title/relation, operations disclosure, run
 * status, conversation/terminal/history tabs, and the operational sections
 * below them.
 *
 * The workspace container keys this component by lineage id, so tab, delete
 * confirmation, diagnostics disclosure and terminal input state reset on a
 * session switch exactly as the container's previous effects did.
 *
 * The operator panel (`HubSessionOperations`) and the tools below the tabs
 * (`HubSessionTools`) are separate components so the run status row and the tab
 * strip keep their own state and neither receives terminal input state.
 */
export default function HubSessionDetail({
  v,
  viewsById,
  admin,
  devices,
  candidates,
  catalog,
  agents,
  run,
  lease,
  live,
  pending,
  unknown,
  busy,
  target,
  workspaceValue,
  workspaceChoices,
  workspacePath,
  manualWorkspace,
  missingPath,
  effectiveTarget,
  deviceName,
  remoteOnly,
  policyState,
  policyError,
  toggleRemoteOnly,
  fullscreen,
  onToggleFullscreen,
  revealStartPanel,
  remove,
  act,
  setSelected,
  setCreating,
  setError,
  setRecoveryOpen,
  setConfirm,
  setTarget,
  setWorkspaceMode,
  setWorkspacePath,
  pendingMessages,
  updatePendingMessages,
  settingsOpen,
  onOpenSettings,
  onCloseSettings,
}: Props) {
  const [tab, setTab] = useState<Tab>("conversation");
  // Run details, diagnostics, checkpoints, copies and deletion are progressive
  // disclosure: one entry in the merged status row opens this dialog.
  const [toolsOpen, setToolsOpen] = useState(false);
  useEffect(() => {
    if (!toolsOpen) return;
    const key = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !busy) setToolsOpen(false);
    };
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  }, [busy, toolsOpen]);
  // The session policy is a Hub fact, not an operator toggle: a connect-only
  // lineage keeps live remote control but refuses history/checkpoint uploads.
  const connectOnly = connectOnlyState(v.state);
  // A stopped session merges its launch summary and controls into the run
  // status row; the full settings stay in the modal.
  const selectedDevice = devices.find((device) => device.id === target);
  const targetBlocked =
    !!selectedDevice &&
    (selectedDevice.online === false || selectedDevice.status === "revoked");
  const workspaceLabel = manualWorkspace
    ? "指定本地仓库"
    : (workspaceChoices.find((choice) => choice.value === workspaceValue)
        ?.label ?? "工作区");
  const canStart =
    !!target && !targetBlocked && !busy && !unknown && !missingPath;
  const operations =
    admin && !live && !pending
      ? {
          summary: target
            ? `${deviceName(target)} · ${workspaceLabel}`
            : "未选择执行位置",
          startLabel: unknown
            ? "确认异常恢复"
            : !target || targetBlocked
              ? "选择 Runner"
              : "启动会话",
          startDisabled: busy || unknown || missingPath,
          onSettings: onOpenSettings,
          onStart: () => {
            if (!canStart) {
              onOpenSettings();
              return;
            }
            void act("start");
          },
        }
      : undefined;
  return (
    <>
      <div className="hub-title">
        <span className={`agent-badge ${v.agent}`}>{agentName(v.agent)}</span>
        <h2>{sessionTitle(v)}</h2>
      </div>
      <p className="hub-id">{v.id}</p>
      {connectOnly && (
        <div
          className="hub-connect-only"
          data-testid="hub-connect-only"
          role="status"
        >
          <span className="hub-policy-badge connect-only">仅连接模式</span>
          <p>
            此会话只通过实时终端控制，不向 Hub
            上传对话历史与检查点；旧历史仍存在，此后不备份。
          </p>
          <button type="button" onClick={() => setTab("terminal")}>
            <SquareTerminal size={14} aria-hidden />
            切换到终端
          </button>
        </div>
      )}
      {v.state.parent && (
        <p className="hub-parent">
          {parentKindLabel(v.state.parent)}来源：
          {viewsById.get(v.state.parent.lineageId)?.title ??
            v.state.parent.lineageId}
          {viewsById.has(v.state.parent.lineageId) && (
            <button
              type="button"
              onClick={() => {
                setSelected(v.state.parent!.lineageId);
                setCreating(false);
              }}
            >
              查看来源会话
            </button>
          )}
        </p>
      )}
      {admin && !live && !pending && (
        <HubSessionOperations
          view={v}
          admin={admin}
          devices={devices}
          candidates={candidates}
          catalog={catalog}
          agents={agents}
          tab={tab}
          busy={busy}
          unknown={unknown}
          missingPath={missingPath}
          target={target}
          onTarget={setTarget}
          workspaceValue={workspaceValue}
          workspaceChoices={workspaceChoices}
          workspacePath={workspacePath}
          manualWorkspace={manualWorkspace}
          onWorkspaceMode={setWorkspaceMode}
          onWorkspacePath={setWorkspacePath}
          deviceName={deviceName}
          remoteOnly={remoteOnly}
          policyState={policyState}
          policyError={policyError}
          onToggleRemoteOnly={toggleRemoteOnly}
          act={act}
          setSelected={setSelected}
          setCreating={setCreating}
          settingsOpen={settingsOpen}
          onCloseSettings={onCloseSettings}
        />
      )}
      <HubRunStatusBar
        run={run}
        admin={admin}
        busy={busy}
        live={live}
        pending={pending}
        fullscreen={fullscreen}
        checkpointRequest={v.state.checkpointRequest}
        syncRequest={v.state.syncRequest}
        canSaveCheckpoint={
          !!v.copies.length || v.state.historyHead.recordCount > 0
        }
        canSync={
          !connectOnly &&
          (!!v.copies.length ||
            v.state.historyHead.recordCount > 0 ||
            candidates.some((c) => c.lineageId === v.id))
        }
        deviceName={deviceName}
        act={act}
        onToggleFullscreen={onToggleFullscreen}
        revealStartPanel={revealStartPanel}
        onOpenTools={() => setToolsOpen(true)}
        operations={operations}
      />
      {unknown && admin && (
        <div className="hub-recovery-banner" role="status">
          <div>
            <strong>停止状态未知，不能直接再次启动</strong>
            <p>
              观察租约只表示 Runner 仍在监听，不能证明旧 Agent
              已停止。请先确认异常恢复，或回到原机确认进程已结束。
            </p>
          </div>
          <button
            type="button"
            onClick={() => {
              // Same-device recovery is the common case: preselect the device
              // that owns the old run and pre-acknowledge the risk so the
              // operator only confirms once. Another device stays a deliberate
              // cross-device choice with an unchecked acknowledgement.
              const previous =
                run?.runtime.deviceId || v.state.lease?.runtime.deviceId || "";
              const usable = devices.find(
                (device) =>
                  device.id === previous &&
                  device.online !== false &&
                  device.status !== "revoked",
              );
              if (!target && usable) setTarget(previous);
              setConfirm(Boolean(usable));
              setError("");
              setRecoveryOpen(true);
            }}
          >
            去确认异常恢复
          </button>
        </div>
      )}
      <SessionTabs
        view={v}
        run={run}
        live={live}
        pending={pending}
        connectOnly={connectOnly}
        tab={tab}
        setTab={setTab}
        pendingMessages={pendingMessages}
        updatePendingMessages={updatePendingMessages}
        onStart={() => act("start")}
      />
      {toolsOpen && (
        <div
          className="recovery-backdrop"
          onMouseDown={(event) => {
            if (event.target === event.currentTarget && !busy) {
              setToolsOpen(false);
            }
          }}
        >
          <section
            className="recovery-dialog hub-tools-dialog"
            role="dialog"
            aria-modal="true"
            aria-label="会话工具"
          >
            <header>
              <div>
                <strong>会话工具</strong>
              </div>
              <button
                type="button"
                aria-label="关闭会话工具"
                disabled={busy}
                onClick={() => setToolsOpen(false)}
              >
                <X size={15} aria-hidden />
              </button>
            </header>
            <div className="hub-tools-dialog-body">
              <HubSessionTools
                view={v}
                admin={admin}
                devices={devices}
                candidates={candidates}
                run={run}
                lease={lease}
                live={live}
                pending={pending}
                unknown={unknown}
                busy={busy}
                effectiveTarget={effectiveTarget}
                missingPath={missingPath}
                deviceName={deviceName}
                revealStartPanel={() => {
                  setToolsOpen(false);
                  revealStartPanel();
                }}
                remove={remove}
                act={act}
              />
            </div>
          </section>
        </div>
      )}
    </>
  );
}
