// Shared translation from Hub error codes to operator-facing copy. One module
// so the workspace, history and terminal surfaces cannot drift.
function rawMessage(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

// The recovery flow must inspect the server code before failure() translates
// it; otherwise the translated copy can never trigger the modal.
export function requiresRecoveryConfirmation(e: unknown): boolean {
  return rawMessage(e).includes("recovery_confirmation_required");
}

// A fenced start can mean a stale Runner runtime is waiting for administrator
// replacement. The caller must load the replacement request before deciding
// whether a recovery confirmation is actually needed.
export function requiresRuntimeReplacement(e: unknown): boolean {
  return rawMessage(e).includes("fenced");
}

export function failure(e: unknown): string {
  const text = rawMessage(e);
  return text.includes("native_busy")
    ? "目标会话正在另一个 AgentRepo 实例或本地 Agent 客户端中运行；请先停止那个终端再启动。"
    : text.includes("native_probe_unknown")
      ? "无法确认会话是否已被占用，启动已取消；请检查原生目录后重试。"
      : text.includes("checkpoint_unverified")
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
