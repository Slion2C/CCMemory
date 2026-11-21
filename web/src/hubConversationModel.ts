import type { Message, StructuredMeta } from "./api";

export type ToolCall = {
  callId?: string;
  name: string;
  summary?: string;
  text: string;
  meta: StructuredMeta;
  pending: boolean;
  error: boolean;
  omitted: boolean;
};

export type ConversationItem =
  | { kind: "text"; role: "user" | "agent"; text: string; time?: string }
  | { kind: "notice"; text: string }
  | { kind: "card"; meta: StructuredMeta; text: string }
  | { kind: "tools"; calls: ToolCall[] };

type RawItem =
  | { kind: "text"; role: "user" | "agent"; text: string; time?: string }
  | { kind: "notice"; text: string }
  | { kind: "card"; meta: StructuredMeta; text: string }
  | { kind: "tool"; call: ToolCall };

function callName(meta: StructuredMeta): string {
  return meta.toolName?.trim() || "工具";
}

/**
 * buildConversationItems normalizes canonical history into user text, agent
 * text, attention cards, and compressed tool runs. Tool results are paired with
 * their callId so one call never renders as two rows.
 */
export function buildConversationItems(
  messages: Message[],
  running = false,
): ConversationItem[] {
  const items: RawItem[] = [];
  const callIndex = new Map<string, number>();

  const pushTool = (call: ToolCall) => {
    items.push({ kind: "tool", call });
    if (call.callId) callIndex.set(call.callId, items.length - 1);
  };

  for (const message of messages) {
    const meta = message.meta;
    if (message.role === "system") {
      if (message.text) items.push({ kind: "notice", text: message.text });
      continue;
    }
    if (
      meta &&
      (meta.kind === "plan" ||
        meta.kind === "question" ||
        meta.kind === "approval_request")
    ) {
      items.push({ kind: "card", meta, text: message.text });
      continue;
    }
    if (meta?.kind === "tool_result") {
      const index = meta.callId ? callIndex.get(meta.callId) : undefined;
      const current = index === undefined ? undefined : items[index];
      if (current?.kind === "tool") {
        const call = current.call;
        items[index!] = {
          kind: "tool",
          call: {
            ...call,
            text: [call.text, message.text].filter(Boolean).join("\n"),
            pending: false,
            error: call.error || Boolean(meta.isError),
            omitted: call.omitted || Boolean(meta.bodyOmitted),
            meta: {
              ...call.meta,
              isError: call.error || Boolean(meta.isError),
              bodyOmitted: call.omitted || Boolean(meta.bodyOmitted),
              files: call.meta.files?.length ? call.meta.files : meta.files,
            },
          },
        };
        continue;
      }
      pushTool({
        callId: meta.callId,
        name: meta.toolName?.trim() || "工具结果",
        summary: meta.summary,
        text: message.text ?? "",
        meta: { ...meta, kind: "tool_call" },
        pending: false,
        error: Boolean(meta.isError),
        omitted: Boolean(meta.bodyOmitted),
      });
      continue;
    }
    if (meta && meta.kind !== "text") {
      if (
        !meta.toolName &&
        !meta.summary &&
        !message.text &&
        !meta.bodyOmitted &&
        !(meta.files?.length ?? 0)
      ) {
        continue;
      }
      pushTool({
        callId: meta.callId,
        name: callName(meta),
        summary: meta.summary,
        text: message.text ?? "",
        meta,
        pending: running,
        error: Boolean(meta.isError),
        omitted: Boolean(meta.bodyOmitted),
      });
      continue;
    }
    if (message.role === "tool") {
      if (!message.text && !meta?.summary) continue;
      pushTool({
        callId: meta?.callId,
        name: meta?.toolName?.trim() || "工具",
        summary: meta?.summary,
        text: message.text ?? "",
        meta: meta ?? { kind: "tool_call", toolName: "工具" },
        pending: false,
        error: Boolean(meta?.isError),
        omitted: Boolean(meta?.bodyOmitted),
      });
      continue;
    }
    if (!message.text) continue;
    items.push({
      kind: "text",
      role: message.role === "user" ? "user" : "agent",
      text: message.text,
      time: message.time,
    });
  }

  const grouped: ConversationItem[] = [];
  for (const item of items) {
    if (item.kind !== "tool") {
      grouped.push(item);
      continue;
    }
    const last = grouped.at(-1);
    if (last?.kind === "tools") last.calls.push(item.call);
    else grouped.push({ kind: "tools", calls: [item.call] });
  }
  return grouped;
}

export function summarizeToolCalls(calls: ToolCall[]): {
  count: number;
  names: string;
  errors: number;
  pending: number;
} {
  const counts = new Map<string, number>();
  for (const call of calls) {
    const name = call.name || "工具";
    counts.set(name, (counts.get(name) ?? 0) + 1);
  }
  const entries = [...counts.entries()];
  const shown = entries.slice(0, 3).map(([name, count]) => `${name} ×${count}`);
  if (entries.length > 3) shown.push(`+${entries.length - 3}`);
  return {
    count: calls.length,
    names: shown.join(" · "),
    errors: calls.filter((call) => call.error).length,
    pending: calls.filter((call) => call.pending).length,
  };
}
