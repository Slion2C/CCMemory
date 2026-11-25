import { recoverySummary, type RecoveryTarget } from "./recoveryCheckpoint";
import type { CheckpointRow, State, View } from "./hubWorkspaceModel";

type Props = {
  view: View;
  admin: boolean;
  checkpointList: CheckpointRow[];
  restorableId?: string;
  latestCheckpoint?: CheckpointRow;
  readyCheckpoint?: CheckpointRow;
  workspaceCheckpoint: boolean;
  checkpointSourceOffline?: boolean;
  checkpointRequest?: State["checkpointRequest"];
  deviceName: (id?: string) => string;
  targetDetail: (targets?: RecoveryTarget[]) => string;
};

/** Native/code checkpoints of one session, including the derived status badge
 * and the optional code snapshot details. */
export default function HubCheckpointSection({
  view: v,
  admin,
  checkpointList,
  restorableId,
  latestCheckpoint,
  readyCheckpoint,
  workspaceCheckpoint,
  checkpointSourceOffline,
  checkpointRequest,
  deviceName,
  targetDetail,
}: Props) {
  if (!(admin || checkpointList.length > 0)) return null;
  return (
    <>
      {(admin || checkpointList.length > 0) && (
        <section className="session-checkpoint" aria-label="原生检查点">
          <strong>
            {workspaceCheckpoint ? "代码与会话检查点" : "原生检查点"}
          </strong>
          <p className="checkpoint-summary">
            {restorableId && latestCheckpoint
              ? `可尝试恢复的检查点覆盖第 ${latestCheckpoint.coversThrough.recordCount} 条记录（${
                  latestCheckpoint.captureMode === "live"
                    ? "运行中保存"
                    : "停止后保存"
                }）。`
              : checkpointList.length > 0
                ? "没有覆盖当前历史头的可恢复检查点；启动或交接仍由服务端校验。"
                : "还没有已上传的原生检查点。"}
          </p>
          {checkpointSourceOffline && (
            <p>
              源设备已离线。可恢复范围以最后确认的检查点为准，离线后的本地修改尚无法核实。
            </p>
          )}
          {v.state.checkpointSync && !checkpointRequest && (
            <p>
              {deviceName(v.state.checkpointSync.deviceId)} ·{" "}
              {v.state.checkpointSync.detail}（
              {new Date(v.state.checkpointSync.createdAt).toLocaleTimeString()}
              ）
            </p>
          )}
          {checkpointList.length > 0 && (
            <details className="checkpoint-list">
              <summary>查看检查点（{checkpointList.length}）</summary>
              <ul>
                {checkpointList.map((cp) => {
                  const hint = v.state.recovery?.[cp.id];
                  const evidence = recoverySummary(cp.status);
                  const targets = targetDetail(hint?.targets);
                  return (
                    <li
                      key={cp.id}
                      className={`checkpoint-${cp.status.key}`}
                      data-checkpoint-id={cp.id}
                      data-checkpoint-status={cp.status.key}
                      data-evidence-count={cp.status.evidenceCount}
                      data-target-count={cp.status.targetCount}
                    >
                      <span>第 {cp.coversThrough.recordCount} 条记录</span>
                      <span>
                        {cp.captureMode === "live"
                          ? "运行中保存"
                          : "停止后保存"}
                      </span>
                      <span
                        className={`checkpoint-badge checkpoint-${cp.status.key}`}
                      >
                        {cp.status.label}
                      </span>
                      {evidence && (
                        <span
                          className="checkpoint-evidence"
                          title={targets ? `验证目标：${targets}` : undefined}
                        >
                          {evidence}
                        </span>
                      )}
                      {readyCheckpoint?.id === cp.id && (
                        <span className="checkpoint-current">
                          当前已验证快照
                        </span>
                      )}
                      {cp.workspace && (
                        <details>
                          <summary>
                            代码快照 {cp.workspace.commit.slice(0, 12)}
                          </summary>
                          <p>
                            <strong>代码环境（Git 远端）</strong>
                            ：从 {cp.workspace.remote}{" "}
                            恢复到独立工作区。恢复文件内容，原 HEAD
                            和暂存划分不会还原。WIP
                            的构建、测试和本机依赖需另行验证。
                          </p>
                          <p>
                            代码树{" "}
                            {(cp.workspace.codeBytes / 1024).toLocaleString(
                              undefined,
                              {
                                maximumFractionDigits: 1,
                              },
                            )}{" "}
                            KiB · 原生文件脱敏 {cp.workspace.redactions ?? 0} 处
                            · 手动清理
                            {cp.workspace.lfsUsed
                              ? " · 含 Git LFS 对象（恢复前需先拉取 LFS）"
                              : ""}
                          </p>
                          <p>
                            <strong>会话与补充资产（Hub 存储）</strong>
                            ：原生记录、清单与附件按内容寻址保存在 Hub，不进入
                            Git 分支。
                          </p>
                          {cp.workspace.supplements &&
                          cp.workspace.supplements.length > 0 ? (
                            <p>
                              Hub 补充文件 {cp.workspace.supplements.length} 个
                              ·{" "}
                              {(
                                cp.workspace.supplements.reduce(
                                  (sum, item) => sum + item.size,
                                  0,
                                ) / 1024
                              ).toLocaleString(undefined, {
                                maximumFractionDigits: 1,
                              })}{" "}
                              KiB：
                              {cp.workspace.supplements
                                .map((item) => item.path)
                                .join("、")}
                            </p>
                          ) : (
                            <p>Hub 补充文件：无</p>
                          )}
                          <p>
                            {cp.savedAt &&
                              new Date(cp.savedAt).toLocaleString()}{" "}
                            ·{" "}
                            {cp.id === restorableId
                              ? "当前恢复点受保护"
                              : "历史版本"}
                          </p>
                          <p>
                            纳入的新文件：
                            {cp.workspace.included?.join("、") || "无"}
                          </p>
                          <p>
                            Git 忽略：
                            {cp.workspace.excluded?.join("、") || "无"}
                            {cp.workspace.excluded?.length ? "（未上传）" : ""}
                          </p>
                        </details>
                      )}
                      {cp.id === restorableId && (
                        <span className="checkpoint-current">当前恢复点</span>
                      )}
                    </li>
                  );
                })}
              </ul>
            </details>
          )}
        </section>
      )}
    </>
  );
}
