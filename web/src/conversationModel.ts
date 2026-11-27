import type { StructuredMeta } from "./api";

/**
 * Shared conversation model for the Local ChatView and the Hub conversation.
 *
 * Both views render the same native record shapes (a tool call and a matching
 * tool result carry the same `callId`), and both group consecutive agent blocks
 * into one visible turn. Keeping the pairing and aggregation rules here stops
 * the two copies from drifting; each view only maps the result to its own item
 * union.
 */

/** The minimum shape a tool card needs to take part in callId pairing. */
export type ToolCardFields = {
  text: string;
  meta: StructuredMeta;
};

export type PairedToolResult = {
  text: string;
  meta: StructuredMeta;
  isError: boolean;
  bodyOmitted: boolean;
};

/**
 * Merge a `tool_result` into the call that owns its callId.
 *
 * Precedence is the one both views previously implemented independently: the
 * call keeps its own metadata, the result can only add an error/omitted flag,
 * and the result's file diff is used only when the call carried none. The two
 * texts are joined so a call summary and its outcome stay in one card.
 */
export function mergePairedToolResult(
  call: ToolCardFields,
  result: ToolCardFields,
): PairedToolResult {
  const isError = Boolean(call.meta.isError || result.meta.isError);
  const bodyOmitted = Boolean(call.meta.bodyOmitted || result.meta.bodyOmitted);
  return {
    text: [call.text, result.text].filter(Boolean).join("\n"),
    isError,
    bodyOmitted,
    meta: {
      ...call.meta,
      isError,
      bodyOmitted,
      files: call.meta.files?.length ? call.meta.files : result.meta.files,
    },
  };
}

/** Index of a rendered call item, addressed by its `callId`. */
export type ToolPairIndex = ReadonlyMap<string, number>;

/** Record where a rendered call item lives; a call without a callId is skipped. */
export function indexToolCall(
  index: Map<string, number>,
  callId: string | undefined,
  position: number,
): void {
  if (callId) index.set(callId, position);
}

/**
 * The rendered call item a `tool_result` belongs to, or undefined when the
 * result has no callId or its call was never rendered (the result must then
 * stand alone instead of being dropped).
 */
export function findToolCall(
  index: ToolPairIndex,
  result: StructuredMeta,
): number | undefined {
  return result.callId ? index.get(result.callId) : undefined;
}

/** How one normalized item participates in turn aggregation. */
export type TurnClassification =
  | { kind: "notice"; text: string }
  | { kind: "user" }
  | { kind: "agent" };

export type ConversationTurn<T> =
  | { kind: "notice"; text: string }
  | { kind: "turn"; role: "user" | "agent"; items: T[] };

/**
 * Group normalized conversation items into visible turns.
 *
 * Rules (identical in both views before this module existed):
 * - a notice is its own block and never joins a turn;
 * - a user text starts a new user turn;
 * - everything else (agent text, tool cards, tool groups) appends to the
 *   current agent turn, or starts one when there is no agent turn open.
 */
export function aggregateTurns<T>(
  items: readonly T[],
  classify: (item: T) => TurnClassification,
): ConversationTurn<T>[] {
  const turns: ConversationTurn<T>[] = [];
  for (const item of items) {
    const kind = classify(item);
    if (kind.kind === "notice") {
      turns.push({ kind: "notice", text: kind.text });
      continue;
    }
    if (kind.kind === "user") {
      turns.push({ kind: "turn", role: "user", items: [item] });
      continue;
    }
    const last = turns.at(-1);
    if (last?.kind === "turn" && last.role === "agent") {
      last.items.push(item);
    } else {
      turns.push({ kind: "turn", role: "agent", items: [item] });
    }
  }
  return turns;
}
