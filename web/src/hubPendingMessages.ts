import type { Message } from "./api";

/** PendingHubMessage is the local echo of a message just written to the running
 * terminal. It is never persisted: canonical history stays the only authority,
 * and the bubble disappears as soon as the matching history record arrives. */
export type PendingHubMessage = {
  id: string;
  text: string;
  sentAt: string;
  baselineUserCount: number;
  /** Last canonical user record visible when this message was sent. It anchors
   * reconciliation when the paged window slides forward or older history is
   * prepended, so the baseline count is never applied to shifted indices. */
  anchorText?: string;
  anchorTime?: string;
  status: "sending" | "sent";
};

/** The synchronous send-start payload shared by the composer and conversation. */
export type PendingSendStart = { id: string; text: string; sentAt: string };

export type PendingMessagesUpdate =
  | PendingHubMessage[]
  | ((current: PendingHubMessage[]) => PendingHubMessage[]);

export const EMPTY_PENDING_MESSAGES: PendingHubMessage[] = [];

/** Local echoes expire after this long: a terminal-only command such as /clear
 * never becomes a canonical user record, so its echo must not stay forever. */
export const PENDING_MESSAGE_MAX_AGE_MS = 120_000;

/** normalizeMessageText compares the written payload with the canonical record:
 * both carry the same user text, but line endings and edge whitespace can differ. */
export function normalizeMessageText(text: string): string {
  return text.replace(/\r\n?/g, "\n").trim();
}

/** One canonical user text record usable for reconciliation. */
function canonicalUserRecords(messages: Message[]): Array<{ text: string; time?: string }> {
  return messages
    .filter(
      (message) =>
        message.role === "user" &&
        (!message.meta || message.meta.kind === "text") &&
        Boolean(message.text),
    )
    .map((message) => ({ text: message.text, time: message.time }));
}

/** countCanonicalUserMessages counts the user text records currently displayed,
 * which becomes the reconciliation baseline of the next outgoing message. */
export function countCanonicalUserMessages(messages: Message[]): number {
  return canonicalUserRecords(messages).length;
}

/** canonicalUserAnchor returns the last displayed user text record, which a new
 * local echo uses to find where its own record can appear. */
export function canonicalUserAnchor(
  messages: Message[],
): { text: string; time?: string } | undefined {
  return canonicalUserRecords(messages).at(-1);
}

function anchorMatches(
  entry: PendingHubMessage,
  record: { text: string; time?: string },
): boolean {
  if (!entry.anchorText) return false;
  if (normalizeMessageText(record.text) !== normalizeMessageText(entry.anchorText)) return false;
  return !entry.anchorTime || !record.time || record.time === entry.anchorTime;
}

/**
 * eligibleStart finds the first canonical user record index a local echo may match.
 * The fast path keeps the original window position. When the history window has
 * slid forward (the anchor left the window) or older pages were prepended (the
 * anchor moved), the anchor is located by identity instead of by a stale index.
 */
function eligibleStart(
  entry: PendingHubMessage,
  records: Array<{ text: string; time?: string }>,
): number {
  if (!entry.anchorText) {
    // Compatibility with echoes created before anchoring existed.
    return Math.min(entry.baselineUserCount, records.length);
  }
  if (entry.baselineUserCount === 0) return 0;

  const expected = entry.baselineUserCount - 1;
  if (expected < records.length && anchorMatches(entry, records[expected])) {
    return entry.baselineUserCount;
  }
  for (let index = records.length - 1; index >= 0; index--) {
    if (anchorMatches(entry, records[index])) return index + 1;
  }
  // The anchor is older than the current window: every visible record is newer.
  return 0;
}

/** pruneExpiredPendingMessages drops local echoes that can no longer be matched. */
export function pruneExpiredPendingMessages(
  pending: PendingHubMessage[],
  nowMs: number,
  maxAgeMs = PENDING_MESSAGE_MAX_AGE_MS,
): PendingHubMessage[] {
  if (!pending.length) return pending;
  const kept = pending.filter((entry) => {
    const sentAt = new Date(entry.sentAt).getTime();
    return Number.isFinite(sentAt) && nowMs - sentAt <= maxAgeMs;
  });
  return kept.length === pending.length ? pending : kept;
}

/**
 * reconcilePendingMessages removes only locally echoed messages whose canonical
 * record has arrived. Matching starts after the stored anchor, so a repeated text
 * that already existed cannot clear the new bubble, two identical sends reconcile
 * one record each in FIFO order, and a slid/prepended window cannot shift the
 * baseline onto old records. Entries still "sending" are never cleared early.
 */
export function reconcilePendingMessages(
  pending: PendingHubMessage[],
  canonicalMessages: Message[],
  nowMs: number,
  maxAgeMs = PENDING_MESSAGE_MAX_AGE_MS,
): PendingHubMessage[] {
  if (!pending.length) return pending;
  const records = canonicalUserRecords(canonicalMessages);
  const matched = new Set<number>();
  const remaining: PendingHubMessage[] = [];
  for (const entry of pruneExpiredPendingMessages(pending, nowMs, maxAgeMs)) {
    if (entry.status === "sending") {
      remaining.push(entry);
      continue;
    }
    const target = normalizeMessageText(entry.text);
    const start = eligibleStart(entry, records);
    let found = false;
    for (let index = start; index < records.length; index++) {
      if (matched.has(index)) continue;
      if (normalizeMessageText(records[index].text) !== target) continue;
      matched.add(index);
      found = true;
      break;
    }
    if (!found) remaining.push(entry);
  }
  return remaining.length === pending.length ? pending : remaining;
}
