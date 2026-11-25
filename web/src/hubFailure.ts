// Shared translation from Hub error codes to operator-facing copy. One module
// so the workspace, history and terminal surfaces cannot drift.
export function failure(e: unknown): string {
  const text = e instanceof Error ? e.message : String(e);
  return text.includes("checkpoint_unverified")
    ? "上次启动被旧版恢复校验阻止，可以重新尝试恢复。"
    : text.includes("checkpoint_lag")
      ? "该 Runner 没有此会话的本地原生副本；请先上传覆盖当前历史头的检查点，或选择持有该副本的 Runner。"
      : text.includes("recovery_confirmation_required")
        ? "旧运行尚无停止证明，需要显式确认异常恢复。"
        : text.includes("fenced")
          ? "运行实例或租约已变化：请在「设备」页确认待替换的运行实例，确认后刷新并重试。"
          : text.includes("protocol_conflict")
            ? "会话状态已变化，或存在运行、预留及租约冲突，请刷新后重试。"
            : text;
}
