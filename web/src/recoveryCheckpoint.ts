/**
 * Derived checkpoint status for the Hub workspace.
 *
 * `Checkpoint.recoverability` is an immutable claim stored with the checkpoint.
 * It is never authority: a read may keep a stored `verified` label even when no
 * accepted evidence backs it. Only the server's derived `state.recovery` map may
 * promote a checkpoint to "verified snapshot", and even that is generic snapshot
 * readiness rather than final start/handoff authorization.
 */

export type HistoryPosition = {
  historyOffset: number;
  recordCount: number;
  chainHash: string;
};

/** The signed runtime identity a recovery target was accepted on. */
export type RecoveryRuntime = {
  deviceId: string;
  runtimeId: string;
  generation: number;
  machineId?: string;
};

/** The signed copy identity a recovery target was accepted on. */
export type RecoveryCopy = {
  copyId: string;
  deviceId: string;
  homeId?: string;
  fileInstanceId?: string;
  nativeKey?: string;
  lineageId?: string;
};

/** One exact runtime/copy pair backed by accepted evidence. */
export type RecoveryTarget = {
  runtime: RecoveryRuntime;
  copy: RecoveryCopy;
  evidenceIds?: string[];
};

/**
 * Derived display metadata for one checkpoint, or `undefined` for checkpoints
 * that never received accepted evidence. Evidence IDs are audit identifiers,
 * not capabilities.
 */
export type RecoveryStatus = {
  effectiveRecoverability?: string;
  evidenceIds?: string[];
  targets?: RecoveryTarget[];
};

export type RecoveryMap = Record<string, RecoveryStatus>;

export type Checkpoint = {
  savedAt?: string;
  claim?: { runtime: { deviceId: string } };
  workspace?: {
    repoKey?: string;
    codeBytes: number;
    redactions?: number;
    commit: string;
    remote: string;
    included?: string[];
    excluded?: string[];
    /** True when the published Git snapshot carries LFS pointers, so a restore
     * must fetch the LFS objects before it can check the tree out. */
    lfsUsed?: boolean;
    /** Worktree assets stored in the Hub content store instead of Git. */
    supplements?: {
      path: string;
      sha256: string;
      size: number;
      mode?: number;
    }[];
  };
  /** The standalone code binding when the checkpoint has no Git workspace. */
  code?: {
    kind?: string;
    snapshotSha?: string;
    treeSha?: string;
  };
  coversThrough: HistoryPosition;
  recoverability: string;
  captureMode: string;
  archived: boolean;
};

export type CheckpointStatusKey =
  "recoverable" | "behind" | "partial" | "history-only" | "archived";

export type CheckpointStatus = {
  key: CheckpointStatusKey;
  label: string;
  /** Number of accepted evidence records the server reported for this checkpoint. */
  evidenceCount: number;
  /** Number of exact runtime/copy targets those records back. */
  targetCount: number;
};

export const emptyHistoryPosition: HistoryPosition = {
  historyOffset: 0,
  recordCount: 0,
  chainHash: "",
};

export function sameHistoryPosition(
  a: HistoryPosition,
  b: HistoryPosition,
): boolean {
  return (
    a.historyOffset === b.historyOffset &&
    a.recordCount === b.recordCount &&
    a.chainHash === b.chainHash
  );
}

/**
 * Resolve the status the UI may show. Archived checkpoints are always archived.
 * A checkpoint is a known verified snapshot only when the server's derived hint
 * says `verified`, the hint carries at least one accepted evidence ID, and the
 * checkpoint covers the server's current history head exactly. A raw `verified`
 * label without that hint, or with no evidence, stays partial and not ready.
 */
export function checkpointStatus(
  cp: Checkpoint,
  id: string,
  recovery: RecoveryMap | undefined,
  head: HistoryPosition,
): CheckpointStatus {
  const hint = recovery?.[id];
  const evidenceCount = hint?.evidenceIds?.length ?? 0;
  const targetCount = hint?.targets?.length ?? 0;
  if (cp.archived)
    return { key: "archived", label: "已归档", evidenceCount, targetCount };

  // No derived hint means no accepted evidence was resolved for this
  // checkpoint. The immutable stored label cannot promote itself.
  const effective =
    hint?.effectiveRecoverability ??
    (cp.recoverability === "verified" ? "partial" : cp.recoverability);

  if (effective === "verified" && evidenceCount > 0) {
    if (sameHistoryPosition(cp.coversThrough, head))
      return {
        key: "recoverable",
        label: "已验证快照",
        evidenceCount,
        targetCount,
      };
    return { key: "behind", label: "落后历史头", evidenceCount, targetCount };
  }
  if (effective === "partial" || effective === "verified")
    return { key: "partial", label: "部分证据", evidenceCount, targetCount };
  return {
    key: "history-only",
    label: "仅历史快照",
    evidenceCount,
    targetCount,
  };
}

/**
 * Compact evidence summary for one row. Archived and unproved checkpoints show
 * no evidence detail; target counts only appear for the verified snapshot tiers.
 */
export function recoverySummary(status: CheckpointStatus): string {
  if (status.key === "archived" || status.evidenceCount === 0) return "";
  const parts = [`证据 ${status.evidenceCount} 条`];
  if (
    status.targetCount > 0 &&
    (status.key === "recoverable" || status.key === "behind")
  )
    parts.push(`验证目标 ${status.targetCount} 个`);
  return parts.join(" · ");
}
