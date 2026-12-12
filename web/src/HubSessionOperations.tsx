import { useEffect, useMemo, useState } from "react";
import { Play, X } from "lucide-react";
import type { AgentInfo, DeviceInfo } from "./api";
import CheckpointBranches from "./CheckpointBranches";
import HandoffPanel from "./HandoffPanel";
import HubCheckpointSection from "./HubCheckpointSection";
import { RemoteOnlyToggle, type Act } from "./HubRunStatusBar";
import HubStartPanel from "./HubStartPanel";
import { failure } from "./hubFailure";
import LiveSyncStatus from "./LiveSyncStatus";
import type { Catalog } from "./ProjectWorkspaces";
import {
  checkpointStatus,
  emptyHistoryPosition,
  type RecoveryTarget,
} from "./recoveryCheckpoint";
import {
  type Candidate,
  type CheckpointRow,
  type ClientPolicyState,
  type Lease,
  type Run,
  type RunnerStartReadiness,
  type View,
  type WorkspaceChoice,
} from "./hubWorkspaceModel";

type OperationsProps = {
  view: View;
  admin: boolean;
  devices: DeviceInfo[];
  candidates: Candidate[];
  catalog: Catalog;
  /** Backend catalogue Agents, forwarded to the handoff target selector. */
  agents?: AgentInfo[];
  tab: "conversation" | "terminal" | "history";
  busy: boolean;
  unknown: boolean;
  missingPath: boolean;
  target: string;
  onTarget: (id: string) => void;
  workspaceValue: string;
  workspaceChoices: WorkspaceChoice[];
  workspacePath: string;
  manualWorkspace: boolean;
  onWorkspaceMode: (mode: string) => void;
  onWorkspacePath: (path: string) => void;
  deviceName: (id?: string) => string;
  remoteOnly: boolean;
  policyState: ClientPolicyState;
  policyError: string;
  onToggleRemoteOnly: () => void;
  act: Act;
  onStartLaunch?: () => Promise<boolean>;
  readinessForDevice?: (deviceId: string) => RunnerStartReadiness;
  selectedReadiness?: RunnerStartReadiness;
  nonGitWorkspace?: boolean;
  onInitGit?: () => void;
  setSelected: (id: string) => void;
  setCreating: (creating: boolean) => void;
  settingsOpen: boolean;
  onCloseSettings: () => void;
};

/** The one-line operations bar of a stopped session. The primary button starts
 * with the remembered configuration; the settings button opens the modal that
 * holds the Runner/workspace choice, policy settings and cross-Agent handoff. */
export default function HubSessionOperations({
  view: v,
  admin,
  devices,
  candidates,
  catalog,
  agents,
  tab,
  busy,
  unknown,
  missingPath,
  target,
  onTarget,
  workspaceValue,
  workspaceChoices,
  workspacePath,
  manualWorkspace,
  onWorkspaceMode,
  onWorkspacePath,
  deviceName,
  remoteOnly,
  policyState,
  policyError,
  onToggleRemoteOnly,
  act,
  onStartLaunch,
  readinessForDevice,
  selectedReadiness,
  nonGitWorkspace,
  onInitGit,
  setSelected,
  setCreating,
  settingsOpen,
  onCloseSettings,
}: OperationsProps) {
  const selectedDevice = devices.find((device) => device.id === target);
  const targetBlocked =
    !!selectedDevice &&
    (selectedDevice.online === false || selectedDevice.status === "revoked");
  const canStart =
    !!target &&
    !targetBlocked &&
    selectedReadiness?.kind !== "needs_checkpoint_offline" &&
    !busy &&
    !unknown &&
    !missingPath;

  useEffect(() => {
    if (!settingsOpen) return;
    const key = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !busy) onCloseSettings();
    };
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  }, [busy, onCloseSettings, settingsOpen]);

  const start = async () => {
    if (!canStart) return;
    const ok = onStartLaunch ? await onStartLaunch() : await act("start");
    if (ok) onCloseSettings();
  };

  if (!settingsOpen) return null;
  return (
    <div
      className="recovery-backdrop"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget && !busy) {
          onCloseSettings();
        }
      }}
    >
          <section
            className="recovery-dialog hub-ops-dialog"
            role="dialog"
            aria-modal="true"
            aria-label="会话操作设置"
          >
            <header>
              <div>
                <strong>会话操作设置</strong>
              </div>
              <button
                type="button"
                aria-label="关闭会话操作设置"
                disabled={busy}
                onClick={onCloseSettings}
              >
                <X size={15} aria-hidden />
              </button>
            </header>
            <div className="hub-ops-dialog-body">
              <section className="hub-policy-settings" aria-label="操控端设置">
                <strong>操控端设置</strong>
                <RemoteOnlyToggle
                  remoteOnly={remoteOnly}
                  state={policyState}
                  error={policyError}
                  onToggle={() => void onToggleRemoteOnly()}
                  testId="hub-remote-only-toggle-settings"
                />
                <p className="panel-hint">
                  仅遥控模式只暂停本浏览器操控会话期间的云端备份；电脑端与其它设备不受影响。
                </p>
              </section>
              <section className="hub-run hub-run-top">
                <HubStartPanel
                  devices={devices}
                  target={target}
                  onTarget={onTarget}
                  busy={busy}
                  unknown={unknown}
                  missingPath={missingPath}
                  onStart={() => void start()}
                  workspaceValue={workspaceValue}
                  workspaceChoices={workspaceChoices}
                  workspacePath={workspacePath}
                  manualWorkspace={manualWorkspace}
                  onWorkspaceMode={onWorkspaceMode}
                  onWorkspacePath={onWorkspacePath}
                  deviceName={deviceName}
                  candidates={candidates}
                  readinessForDevice={readinessForDevice}
                  selectedReadiness={selectedReadiness}
                  nonGitWorkspace={nonGitWorkspace}
                  onInitGit={onInitGit}
                />
              </section>
              {(tab === "conversation" || tab === "terminal") && (
                <HandoffPanel
                  key={v.id}
                  admin={admin}
                  sessionId={v.id}
                  sourceAgent={v.agent}
                  agents={agents}
                  projectId={v.state.projectId ?? ""}
                  devices={devices}
                  candidates={candidates}
                  workspaces={catalog.workspaces}
                  workspaceDefaults={
                    v.state.projectId
                      ? catalog.projects[v.state.projectId]?.defaults
                      : undefined
                  }
                  onOpenSession={(id) => {
                    setSelected(id);
                    setCreating(false);
                  }}
                />
              )}
            </div>
            <footer className="hub-ops-dialog-actions">
              <button type="button" disabled={busy} onClick={onCloseSettings}>
                取消
              </button>
              <button
                type="button"
                className="primary"
                data-testid="hub-ops-dialog-start"
                disabled={!canStart}
                onClick={() => void start()}
              >
                <Play size={14} aria-hidden />
                {selectedReadiness?.kind === "needs_checkpoint_online"
                  ? "保存检查点并启动"
                  : "启动会话"}
              </button>
            </footer>
          </section>
    </div>
  );
}

type ToolsProps = {
  view: View;
  admin: boolean;
  devices: DeviceInfo[];
  candidates: Candidate[];
  run?: Run;
  lease?: Lease;
  live: boolean;
  pending: boolean;
  unknown: boolean;
  busy: boolean;
  effectiveTarget: string;
  missingPath: boolean;
  deviceName: (id?: string) => string;
  revealStartPanel: () => void;
  remove: () => void;
  act: Act;
};

/** Everything below the tab strip: run/retry state, checkpoint branches and
 * list, the controlled diagnostics disclosure, isolated worktrees, local copies
 * and the folded delete action.
 *
 * Checkpoint derivation lives here so the detail body only owns the session
 * identity, the operator panel and the tab strip. */
export function HubSessionTools({
  view: v,
  admin,
  devices,
  candidates,
  run,
  lease,
  live,
  pending,
  unknown,
  busy,
  effectiveTarget,
  missingPath,
  deviceName,
  revealStartPanel,
  remove,
  act,
}: ToolsProps) {
  const [diagnosticsOpen, setDiagnosticsOpen] = useState(false);
  const [removeArmed, setRemoveArmed] = useState(false);
  const stoppedOnSource =
    run?.state === "stopped" &&
    !!run.evidence &&
    run.copyId === lease?.copyId &&
    run.runtime.deviceId === lease.runtime.deviceId;
  const observedNative = lease?.mode === "observed" && !stoppedOnSource;
  const workspaceCheckpoint = !observedNative && v.repoKey.startsWith("git:");
  const checkpointRequest = v.state.checkpointRequest;
  const checkpointList: CheckpointRow[] = useMemo(
    () =>
      Object.entries(v.state.checkpoints ?? {})
        .map(([id, cp]) => ({
          id,
          ...cp,
          status: checkpointStatus(
            cp,
            id,
            v.state.recovery,
            v.state.historyHead ?? emptyHistoryPosition,
          ),
        }))
        .sort(
          (a, b) =>
            b.coversThrough.recordCount - a.coversThrough.recordCount ||
            (b.savedAt ?? "").localeCompare(a.savedAt ?? ""),
        ),
    [v],
  );
  // Selection and summaries use the derived status, never the immutable raw label.
  // A restore attempt names the attempt hint; only the proof hint earns the verified badge.
  const restorableId = v.state.restorable
    ? v.state.restorableCheckpoint
    : undefined;
  const latestCheckpoint = checkpointList.find(
    (cp) =>
      !cp.archived &&
      (cp.recoverability === "verified" || cp.recoverability === "partial"),
  );
  const readyCheckpoint =
    v.state.recoverable && v.state.recoverableCheckpoint
      ? checkpointList.find(
          (cp) =>
            cp.id === v.state.recoverableCheckpoint &&
            cp.status.key === "recoverable",
        )
      : undefined;
  const checkpointSourceOffline =
    latestCheckpoint?.workspace &&
    devices.some(
      (d) => d.id === latestCheckpoint.claim?.runtime.deviceId && !d.online,
    );
  // A persisted failure may refer to the former native-proof requirement or an older head.
  const startFailure =
    run?.failure?.message?.includes("checkpoint_lag") && v.state.restorable
      ? "检查点已覆盖最新历史，可以重新尝试恢复。"
      : run?.failure?.message;
  const failureText = startFailure
    ? failure(startFailure)
    : run?.failure
      ? `启动未完成：${run.failure.reason}`
      : "";
  // Target detail stays summary-only: device and runtime generation, no paths,
  // copy native keys, evidence IDs, nonces or raw verifier output.
  const targetDetail = (targets?: RecoveryTarget[]) =>
    targets?.length
      ? targets
          .map(
            (item) =>
              `${deviceName(item.runtime.deviceId)} · 第 ${item.runtime.generation} 代`,
          )
          .join("、")
      : "";
  const boundCopies = new Map(Object.entries(v.state.deviceCopies ?? {}));
  // Imported sessions can be listening before their first managed binding.
  if (lease?.copyId && !boundCopies.has(lease.runtime.deviceId))
    boundCopies.set(lease.runtime.deviceId, lease.copyId);
  for (const c of candidates) {
    if (
      c.lineageId === v.id &&
      c.selected &&
      c.present &&
      !boundCopies.has(c.deviceId)
    )
      boundCopies.set(c.deviceId, c.copyId || c.id);
  }
  const currentCopies = (v.copies ?? []).filter(
    (c) => boundCopies.get(c.deviceId) === c.copyId,
  );
  const historicalCopies = (v.copies ?? []).filter(
    (c) => boundCopies.get(c.deviceId) !== c.copyId,
  );
  return (
    <>
      <section className="hub-run">
        {run?.worktree && run.worktree.status !== "removed" && (
          <p className="panel-hint">
            会话工作区：<code>{run.worktree.path}</code>
          </p>
        )}
        {pending && <p role="status">等待 Runner 准备目录与原生会话</p>}
        {failureText && <p className="banner error">{failureText}</p>}
        {admin && !live && !pending && run && (
          <div className="hub-retry-start">
            <button
              type="button"
              data-testid="hub-retry-start"
              disabled={busy || !effectiveTarget || unknown || missingPath}
              title={
                !effectiveTarget
                  ? "没有可用于继续启动的执行 Runner"
                  : unknown
                    ? "停止状态未知，需先完成异常恢复"
                    : missingPath
                      ? "请先选择或填写会话工作区"
                      : undefined
              }
              onClick={() => void act("start")}
            >
              重新尝试启动
            </button>
            {(!effectiveTarget || unknown || missingPath) && (
              <p
                className="panel-hint"
                role="status"
                data-testid="hub-retry-start-hint"
              >
                {!effectiveTarget
                  ? "暂无可用执行 Runner，需在启动设置中选择。"
                  : unknown
                    ? "停止状态未知，需先完成异常恢复。"
                    : "尚未填写会话工作区路径。"}
                <button type="button" onClick={revealStartPanel}>
                  展开启动设置
                </button>
              </p>
            )}
          </div>
        )}
        {run?.abortIntegration && (
          <p role="status">
            {run.abortIntegration === "pending"
              ? "等待 Runner 安全撤销本次准备"
              : run.abortMessage}
          </p>
        )}
        {admin &&
          run?.integration?.status === "conflict" &&
          ["stopped", "not_started"].includes(run.state) &&
          !run.abortIntegration && (
            <button
              disabled={busy}
              onClick={() => void act("abort_merge", false, undefined, run.id)}
            >
              撤销本次未完成的合并
            </button>
          )}
        {run?.integration && (
          <div className="integration-result" role="status">
            <strong>{run.integration.message}</strong>
            <small>
              本次尝试：{new Date(run.integration.at).toLocaleString()}
              ；后续冲突处理由会话或用户完成。
            </small>
            {!!run.integration.conflicts?.length && (
              <details>
                <summary>
                  本次冲突文件（{run.integration.conflicts.length}）
                </summary>
                <ul>
                  {run.integration.conflicts.map((f) => (
                    <li key={f}>
                      <code>{f}</code>
                    </li>
                  ))}
                </ul>
              </details>
            )}
            {!live && !pending && <p>当前会话尚未运行。</p>}
          </div>
        )}
        {admin &&
          run?.integration &&
          ["conflict", "refused", "interrupted"].includes(
            run.integration.status,
          ) && (
            <div className="worktree-alternative">
              <p>
                可在会话中处理，也可改用独立
                worktree；新工作树不携带此目录的未提交修改。
              </p>
              {live || pending ? (
                <p>先点击“停止运行”，确认停止后即可创建独立 worktree。</p>
              ) : (
                <button
                  disabled={
                    busy ||
                    !["stopped", "not_started"].includes(run.state)
                  }
                  onClick={() =>
                    void act("start", false, undefined, undefined, {
                      deviceId: run.runtime.deviceId,
                      workspaceMode: "worktree",
                      sourceRunId: run.id,
                      createWorkspace: false,
                    })
                  }
                >
                  从本次来源创建独立 worktree 并启动
                </button>
              )}
            </div>
          )}
        {run?.state === "stopped" && (
          <p className="panel-hint">运行已停止；原副本与历史保留。</p>
        )}
      </section>
      {admin &&
        startFailure?.includes("checkpoint_lag") &&
        !restorableId &&
        latestCheckpoint && (
          <p className="panel-hint">
            原会话及其最新历史会保留。
            <button disabled={busy} onClick={() => void act("fork")}>
              从最新可恢复检查点创建分支
            </button>
          </p>
        )}
      <CheckpointBranches
        branches={(v.branches ?? []).map((branch) => ({
          id: branch.id,
          source: deviceName(branch.deviceId),
          createdAt: branch.createdAt,
          records: branch.head.recordCount,
          baseRecords: branch.base.recordCount,
          checkpointLabel: branch.checkpoint
            ? checkpointStatus(
                branch.checkpoint,
                "",
                undefined,
                branch.head,
              ).label
            : "恢复检查点尚未保存",
          savedRecords: branch.checkpoint?.coversThrough.recordCount,
          hasCode: !!branch.checkpoint?.workspace,
          saving: !!branch.progress && branch.progress.stage !== "FAILED",
          detail: branch.progress?.detail,
        }))}
        admin={admin}
        busy={busy}
        onAction={async (action, branchId) => {
          await act(action, false, undefined, undefined, { branchId });
        }}
      />
      <details
        className="session-diagnostics"
        data-testid="session-diagnostics"
        open={diagnosticsOpen}
        onToggle={(event) => setDiagnosticsOpen(event.currentTarget.open)}
      >
        <summary>同步诊断</summary>
        {/* Mounted only while open: a collapsed diagnostics panel must
            not poll the Hub in the background. */}
        {diagnosticsOpen && <LiveSyncStatus lineageId={v.state.lineageId} />}
        {v.state.historyGap && <p>此分支带有历史缺口标记。</p>}
      </details>
      <HubCheckpointSection
        view={v}
        admin={admin}
        checkpointList={checkpointList}
        restorableId={restorableId}
        latestCheckpoint={latestCheckpoint}
        readyCheckpoint={readyCheckpoint}
        workspaceCheckpoint={workspaceCheckpoint}
        checkpointSourceOffline={checkpointSourceOffline}
        checkpointRequest={checkpointRequest}
        deviceName={deviceName}
        targetDetail={targetDetail}
      />
      {Object.values(v.state.runs)
        .filter(
          (r) => r.worktree && !r.worktree.bound && r.worktree.status !== "removed",
        )
        .map((r) => {
          const w = r.worktree!;
          const stopped = ["stopped", "failed", "not_started"].includes(
            r.state,
          );
          return (
            <details key={r.id} className="hub-copies">
              <summary>
                {stopped ? "历史隔离工作区" : "运行隔离工作区"} ·{" "}
                {deviceName(r.runtime.deviceId)}
              </summary>
              <p>{w.path}</p>
              <p>
                {
                  {
                    restored: "已检出检查点",
                    clean: "内容与检出版本一致",
                    modified: "有本地变化",
                    blocked: "清理已阻止，请先保存修改",
                    cleanup_requested: "等待设备安全清理",
                    discard_requested: "等待设备丢弃目录",
                  }[w.status]
                }
              </p>
              {admin && stopped && (
                <button
                  disabled={busy}
                  onClick={() =>
                    void act("cleanup_worktree", false, undefined, r.id)
                  }
                >
                  安全清理
                </button>
              )}
              {admin && stopped && w.status === "blocked" && (
                <button
                  disabled={busy}
                  onClick={() => {
                    if (
                      window.confirm(
                        "永久丢弃此隔离目录中的全部本地修改和忽略文件？",
                      )
                    )
                      void act("discard_worktree", false, undefined, r.id);
                  }}
                >
                  确认丢弃修改
                </button>
              )}
            </details>
          );
        })}
      {admin &&
        run?.state === "not_started" &&
        run.failure?.reason === "preparation_failed" &&
        run.restoreCheckpointId && (
          <button
            disabled={busy}
            onClick={() => void act("retry_restore", false, undefined, run.id)}
          >
            重试此工作区恢复
          </button>
        )}
      <details className="hub-copies">
        <summary>本地副本（{currentCopies.length}）</summary>
        {currentCopies.length === 0 && <p>暂无当前绑定的本地副本。</p>}
        {currentCopies.map((c) => (
          <p key={c.copyId}>
            {deviceName(c.deviceId)} · {c.nativeKey}
          </p>
        ))}
      </details>
      {historicalCopies.length > 0 && (
        <details className="hub-copies">
          <summary>副本历史（{historicalCopies.length}）</summary>
          <p>以下记录已不再是 Runner 当前绑定的副本，不计入本地副本数量。</p>
          {historicalCopies.map((c) => (
            <p key={c.copyId}>
              {deviceName(c.deviceId)} · {c.nativeKey}
            </p>
          ))}
        </details>
      )}
      {admin && (
        <details className="hub-danger">
          <summary>删除会话</summary>
          <p>
            删除 Hub 保存的会话、已同步历史和检查点。Runner
            上的原生会话文件不受影响，删除后仍可重新导入。
          </p>
          {removeArmed ? (
            <>
              <p role="alert">此操作不可撤销。</p>
              <div className="hub-danger-actions">
                <button disabled={busy} onClick={() => void remove()}>
                  确认删除
                </button>
                <button disabled={busy} onClick={() => setRemoveArmed(false)}>
                  取消
                </button>
              </div>
            </>
          ) : (
            <button
              disabled={busy || live || pending || unknown}
              onClick={() => setRemoveArmed(true)}
            >
              删除会话
            </button>
          )}
          {(live || pending || unknown) && (
            <p>
              请先停止运行或取消待启动任务；状态未知的运行需先完成异常恢复。
            </p>
          )}
        </details>
      )}
    </>
  );
}
