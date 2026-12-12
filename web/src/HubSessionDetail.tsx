import { useEffect, useState } from "react";
import { SquareTerminal, X } from "lucide-react";
import { agentName, type AgentInfo, type DeviceInfo } from "./api";
import GitInitWizard from "./GitInitWizard";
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
  runnerStartReadiness,
  sessionTitle,
  type Candidate,
  type ClientPolicyState,
  type Lease,
  type Run,
  type View,
  type WorkspaceChoice,
} from "./hubWorkspaceModel";

type Tab = "conversation" | "terminal" | "history";

const EMPTY_INPUT_STATE: TerminalInputState = {
  connection: "connecting",
  writable: false,
  writer: false,
  reason: "",
  modePending: false,
};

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
  /** Terminal input state is owned by the detail body so the run status row can
   * show write permission; the tab strip only renders the terminal. */
  inputState: TerminalInputState;
  inputApi: TerminalInputApi | null;
  onInputApi: (api: TerminalInputApi | null) => void;
  onInputState: (state: TerminalInputState) => void;
};

/** The conversation/terminal/history tab strip. The live terminal input state
 * is lifted to the detail body, which renders the top status row. */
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
  inputState,
  inputApi,
  onInputApi,
  onInputState,
}: SessionTabsProps) {
  const terminalLive = !!run && ["running", "initializing"].includes(run.state);
  const terminalIdle = tab === "terminal" && !terminalLive;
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
              compact
              onInputApi={onInputApi}
              onInputState={onInputState}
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
            inputState={inputState}
            inputApi={inputApi}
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
  // Terminal first: opening a session lands on the live PTY when it is
  // running, matching the local SessionPanel. 对话 and 历史 stay one click
  // away as explicit second views.
  const [tab, setTab] = useState<Tab>("terminal");
  // Run details, diagnostics, checkpoints, copies and deletion are progressive
  // disclosure: one entry in the merged status row opens this dialog.
  const [toolsOpen, setToolsOpen] = useState(false);
  // The terminal lives in the tab pane, but its input state drives the write
  // permission and takeover affordance in the status row, so the detail body
  // owns it.
  const [terminalInputApi, setTerminalInputApi] =
    useState<TerminalInputApi | null>(null);
  const [terminalInputState, setTerminalInputState] =
    useState<TerminalInputState>(EMPTY_INPUT_STATE);
  const [gitInitTarget, setGitInitTarget] = useState<{
    deviceId: string;
    path: string;
  } | null>(null);
  const [gitInitDone, setGitInitDone] = useState("");
  const terminalLive = !!run && ["running", "initializing"].includes(run.state);
  useEffect(() => {
    if (terminalLive) return;
    setTerminalInputApi(null);
    setTerminalInputState({ ...EMPTY_INPUT_STATE });
  }, [terminalLive]);
  // One-click "checkpoint then start": when the chosen Runner lacks a local
  // copy and the latest checkpoint lags, capture from an online source Runner
  // first and launch automatically once restorable.
  const [autoStart, setAutoStart] = useState<{
    target: string;
    sourceName: string;
  } | null>(null);
  useEffect(() => {
    if (!autoStart) return;
    if (live || pending) {
      setAutoStart(null);
      return;
    }
    if (v.state.checkpointRequest?.stage === "FAILED") {
      setAutoStart(null);
      return;
    }
    if (v.state.restorable && !v.state.checkpointRequest) {
      setAutoStart(null);
      void act("start");
    }
  }, [
    act,
    autoStart,
    live,
    pending,
    v.state.checkpointRequest,
    v.state.restorable,
  ]);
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
  const relocatingWorkspace =
    workspaceValue === "auto" || workspaceValue === "worktree";
  // The workspace the operator actually selected. "default" is the recorded
  // continuation directory and may be a Runner-managed workspace created by an
  // earlier launch, which is not the native session's own directory.
  const selectedWorkspacePath = manualWorkspace
    ? workspacePath.trim()
    : workspaceChoices.find((choice) => choice.value === workspaceValue)?.path;
  const nativeCwdFor = (deviceId: string) =>
    candidates.find(
      (candidate) =>
        candidate.deviceId === deviceId &&
        candidate.lineageId === v.id &&
        candidate.present,
    )?.cwd ??
    (v.workspace?.deviceId === deviceId ? v.workspace.cwd : undefined);
  // A selected workspace whose catalog entry is a plain directory is the
  // guided Git-init target. A successful init hides the reminder immediately;
  // the catalog report then confirms the repository kind.
  const normalizedWorkspacePath = (value: string) =>
    value.replace(/\\/g, "/").replace(/\/+$/, "").toLowerCase();
  const selectedCatalogWorkspace = selectedWorkspacePath
    ? Object.values(catalog.workspaces).find(
        (workspace) =>
          workspace.deviceId === (target || effectiveTarget) &&
          normalizedWorkspacePath(workspace.path) ===
            normalizedWorkspacePath(selectedWorkspacePath),
      )
    : undefined;
  const gitInitWorkspace =
    admin &&
    !live &&
    !pending &&
    selectedCatalogWorkspace?.kind === "directory" &&
    selectedCatalogWorkspace.status === "available" &&
    gitInitDone !==
      `${selectedCatalogWorkspace.deviceId}:${selectedCatalogWorkspace.path}`
      ? selectedCatalogWorkspace
      : undefined;
  // Which device currently holds workspace files. The catalog reports a
  // bounded count for non-Git directories; a source with files can capture the
  // checkpoint that a different Runner needs.
  const workspaceContentFor = (deviceId: string, path: string) =>
    Object.values(catalog.workspaces).find(
      (workspace) =>
        workspace.deviceId === deviceId &&
        normalizedWorkspacePath(workspace.path) ===
          normalizedWorkspacePath(path),
    );
  const contentSources = Object.entries(v.state.deviceWorkspaces ?? {})
    .map(([deviceId, path]) => ({
      deviceId,
      path,
      files: workspaceContentFor(deviceId, path)?.files ?? 0,
      online: devices.find((device) => device.id === deviceId)?.online !== false,
    }))
    .filter((source) => source.files > 0);
  const targetId = target || effectiveTarget;
  const sourceElsewhere = contentSources.find(
    (source) => source.deviceId !== targetId,
  );
  const targetHasContent = contentSources.some(
    (source) => source.deviceId === targetId,
  );
  const restorableCheckpoint =
    v.state.restorable && v.state.restorableCheckpoint
      ? v.state.checkpoints?.[v.state.restorableCheckpoint]
      : undefined;
  const noFileSnapshot =
    admin &&
    !live &&
    !pending &&
    !!restorableCheckpoint &&
    !restorableCheckpoint.workspace &&
    !restorableCheckpoint.code;
  const readinessForDevice = (deviceId: string) =>
    runnerStartReadiness(v, deviceId, devices, {
      relocatingWorkspace,
      workspacePath: selectedWorkspacePath,
      nativeCwd: nativeCwdFor(deviceId),
    });
  const selectedReadiness = target ? readinessForDevice(target) : undefined;
  // A failed start clears the picker but keeps the run's Runner in
  // effectiveTarget. The retry and its checkpoint hint must follow that Runner,
  // not an empty picker.
  const retryTarget = target || effectiveTarget;
  const retryReadiness = retryTarget
    ? readinessForDevice(retryTarget)
    : undefined;
  const startWithAutoCheckpoint = async (
    deviceId = retryTarget,
  ): Promise<boolean> => {
    const readiness = deviceId
      ? readinessForDevice(deviceId)
      : selectedReadiness;
    if (readiness?.kind === "needs_checkpoint_online") {
      setAutoStart({
        target: deviceId,
        sourceName: readiness.sourceDeviceName || "源 Runner",
      });
      const ok = await act("checkpoint");
      if (!ok) setAutoStart(null);
      return ok;
    }
    return await act("start");
  };
  const workspaceLabel = manualWorkspace
    ? "指定本地仓库"
    : (workspaceChoices.find((choice) => choice.value === workspaceValue)
        ?.label ?? "工作区");
  const canStart =
    !!target &&
    !targetBlocked &&
    !busy &&
    !unknown &&
    !missingPath &&
    selectedReadiness?.kind !== "needs_checkpoint_offline";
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
              : selectedReadiness?.kind === "needs_checkpoint_online"
                ? "保存检查点并启动"
                : selectedReadiness?.kind === "needs_checkpoint_offline"
                  ? "需源 Runner 上线"
                  : "启动会话",
          startDisabled:
            busy ||
            unknown ||
            missingPath ||
            selectedReadiness?.kind === "needs_checkpoint_offline",
          onSettings: onOpenSettings,
          onStart: () => {
            if (!canStart) {
              onOpenSettings();
              return;
            }
            void startWithAutoCheckpoint();
          },
          target,
          runnerOptions: devices.map((device) => {
            const readiness = readinessForDevice(device.id);
            const unsupported =
              !!device.os && device.os !== "windows" && device.os !== "linux";
            const detail =
              device.status === "revoked"
                ? "已撤销"
                : device.online === false
                  ? "离线"
                  : unsupported
                    ? "暂不支持受管执行"
                    : (readiness?.optionSuffix ?? "").replace(/^ · /, "");
            return {
              id: device.id,
              name: device.name || device.id,
              detail,
              disabled:
                device.online === false ||
                device.status === "revoked" ||
                unsupported,
              title: readiness?.hint || undefined,
            };
          }),
          onTarget: setTarget,
        }
      : undefined;
  const canQuickCheckpointRetry =
    admin &&
    !live &&
    !pending &&
    !!run?.failure &&
    (run.failure.message || run.failure.reason || "").includes(
      "checkpoint_lag",
    ) &&
    retryReadiness?.kind === "needs_checkpoint_online";
  return (
    <>
      <div className="hub-header">
        <div className="hub-heading">
          <div className="hub-title">
            <span className={`agent-badge ${v.agent}`}>
              {agentName(v.agent)}
            </span>
            <h2>{sessionTitle(v)}</h2>
          </div>
          <p className="hub-id">{v.id}</p>
        </div>
        <HubRunStatusBar
          run={run}
          admin={admin}
          busy={busy}
          live={live}
          pending={pending}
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
          inputState={terminalLive ? terminalInputState : undefined}
          onRequestInput={
            terminalLive && terminalInputApi
              ? () => void terminalInputApi.requestControl("user")
              : undefined
          }
          revealStartPanel={revealStartPanel}
          onOpenTools={() => setToolsOpen(true)}
          operations={operations}
          autoStartMessage={
            autoStart
              ? `正在从 ${autoStart.sourceName} 自动保存检查点，完成后将自动在 ${deviceName(autoStart.target)} 启动…`
              : undefined
          }
          onCancelAutoStart={autoStart ? () => setAutoStart(null) : undefined}
          onCheckpointAndRetry={
            canQuickCheckpointRetry
              ? () => void startWithAutoCheckpoint()
              : undefined
          }
        />
      </div>
      {gitInitWorkspace && (
        <p className="hub-git-init-hint" role="status">
          <span>非 Git 工作区 · 已启用目录快照</span>
          <button
            type="button"
            data-testid="hub-git-init"
            onClick={() =>
              setGitInitTarget({
                deviceId: gitInitWorkspace.deviceId,
                path: gitInitWorkspace.path,
              })
            }
          >
            初始化 Git（推荐）
          </button>
        </p>
      )}
      {noFileSnapshot && (
        <p
          className="hub-git-init-hint hub-no-file-snapshot"
          role="alert"
          data-testid="hub-no-file-snapshot"
        >
          <span>
            当前检查点没有文件快照；在另一台 Runner 启动时工作区将为空。
          </span>
          {sourceElsewhere && (
            <button
              type="button"
              data-testid="hub-save-source-checkpoint"
              onClick={() =>
                void act("checkpoint", false, undefined, undefined, {
                  deviceId: sourceElsewhere.deviceId,
                })
              }
            >
              在 {deviceName(sourceElsewhere.deviceId)} 保存检查点
            </button>
          )}
        </p>
      )}
      {!noFileSnapshot && sourceElsewhere && !targetHasContent && (
        <p
          className="hub-git-init-hint hub-source-hint"
          role="status"
          data-testid="hub-source-hint"
        >
          <span>
            文件在 {deviceName(sourceElsewhere.deviceId)} 的工作区（
            {sourceElsewhere.files} 个）
          </span>
          <button
            type="button"
            data-testid="hub-save-source-checkpoint"
            onClick={() =>
              void act("checkpoint", false, undefined, undefined, {
                deviceId: sourceElsewhere.deviceId,
              })
            }
          >
            在那台 Runner 保存检查点
          </button>
        </p>
      )}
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
          onStartLaunch={startWithAutoCheckpoint}
          readinessForDevice={readinessForDevice}
          selectedReadiness={selectedReadiness}
          nonGitWorkspace={!!gitInitWorkspace}
          onInitGit={
            gitInitWorkspace
              ? () => {
                  onCloseSettings();
                  setGitInitTarget({
                    deviceId: gitInitWorkspace.deviceId,
                    path: gitInitWorkspace.path,
                  });
                }
              : undefined
          }
          setSelected={setSelected}
          setCreating={setCreating}
          settingsOpen={settingsOpen}
          onCloseSettings={onCloseSettings}
        />
      )}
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
        inputState={terminalInputState}
        inputApi={terminalInputApi}
        onInputApi={setTerminalInputApi}
        onInputState={setTerminalInputState}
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
      {gitInitTarget && (
        <GitInitWizard
          deviceId={gitInitTarget.deviceId}
          deviceName={deviceName(gitInitTarget.deviceId)}
          path={gitInitTarget.path}
          onClose={() => setGitInitTarget(null)}
          onInitialized={async () => {
            setGitInitDone(
              `${gitInitTarget.deviceId}:${gitInitTarget.path}`,
            );
            // Freeze the initialized workspace immediately so its files are
            // protected before the operator switches Runners.
            await act("checkpoint", false, undefined, undefined, {
              deviceId: gitInitTarget.deviceId,
            });
          }}
        />
      )}
    </>
  );
}
