import { useCallback, useEffect, useState } from "react";
import {
  EMPTY_PENDING_MESSAGES,
  type PendingHubMessage,
  type PendingMessagesUpdate,
} from "./hubPendingMessages";

function withoutSession(
  bySession: Record<string, PendingHubMessage[]>,
  sessionId: string,
): Record<string, PendingHubMessage[]> {
  if (!(sessionId in bySession)) return bySession;
  const copy = { ...bySession };
  delete copy[sessionId];
  return copy;
}

/**
 * usePendingHubMessages owns the local send echoes of one workspace, keyed by
 * lineage. Keeping them out of the 2000-line workspace body keeps the tab-switch
 * persistence and the stop cleanup in one testable place.
 */
export function usePendingHubMessages(
  sessionId: string,
  running: boolean,
): {
  pending: PendingHubMessage[];
  update: (change: PendingMessagesUpdate) => void;
} {
  const [bySession, setBySession] = useState<
    Record<string, PendingHubMessage[]>
  >({});
  const update = useCallback(
    (change: PendingMessagesUpdate) => {
      if (!sessionId) return;
      setBySession((current) => {
        const list = current[sessionId] ?? EMPTY_PENDING_MESSAGES;
        const next = typeof change === "function" ? change(list) : change;
        if (next === list) return current;
        if (!next.length) return withoutSession(current, sessionId);
        return { ...current, [sessionId]: next };
      });
    },
    [sessionId],
  );
  useEffect(() => {
    // A stopped session cannot sync a local echo any more; drop it instead of
    // leaving a zombie bubble behind.
    if (running || !sessionId) return;
    setBySession((current) => withoutSession(current, sessionId));
  }, [sessionId, running]);
  const pending = sessionId
    ? (bySession[sessionId] ?? EMPTY_PENDING_MESSAGES)
    : EMPTY_PENDING_MESSAGES;
  return { pending, update };
}
