import type { Message, StructuredMeta } from "./api";

export type ChatItem =
  | { kind: "text"; role: string; text: string; time?: string }
  | { kind: "notice"; text: string }
  | { kind: "tool"; meta: StructuredMeta; text: string; time?: string; pending: boolean };

export const roleLabels: Record<string, string> = {
  user: "我",
  assistant: "Agent",
};

/**
 * groupMessages pairs a tool call with the result that carries its callId, so
 * one card shows the invocation and its outcome instead of two unrelated rows.
 * A call without a result stays pending; an unmatched result becomes its own
 * card rather than being dropped.
 */
export function groupMessages(messages: Message[], running: boolean): ChatItem[] {
  const items: ChatItem[] = [];
  const byCall = new Map<string, number>();
  for (const message of messages) {
    const meta = message.meta;
    // A plain turn still carries Kind=text from the structured decoder; only
    // non-text kinds become cards.
    if (!meta || meta.kind === "text") {
      if (!message.text) continue;
      if (message.role === "system") {
        items.push({ kind: "notice", text: message.text });
        continue;
      }
      items.push({ kind: "text", role: message.role, text: message.text, time: message.time });
      continue;
    }
    if (meta.kind === "system_notice") {
      if (message.text) items.push({ kind: "notice", text: message.text });
      continue;
    }
    if (meta.kind === "tool_result") {
      const index = meta.callId ? byCall.get(meta.callId) : undefined;
      if (index !== undefined) {
        const current = items[index];
        if (current && current.kind === "tool") {
          items[index] = {
            ...current,
            pending: false,
            text: [current.text, message.text].filter(Boolean).join("\n"),
            meta: {
              ...current.meta,
              isError: current.meta.isError || meta.isError,
              bodyOmitted: current.meta.bodyOmitted || meta.bodyOmitted,
              files: current.meta.files?.length ? current.meta.files : meta.files,
            },
          };
          continue;
        }
      }
      items.push({
        kind: "tool",
        meta: { ...meta, kind: "tool_call", toolName: meta.toolName || "工具结果" },
        text: message.text,
        time: message.time,
        pending: false,
      });
      continue;
    }
    const item: ChatItem = {
      kind: "tool",
      meta,
      text: message.text,
      time: message.time,
      pending: meta.kind === "tool_call" && running,
    };
    if (meta.callId) byCall.set(meta.callId, items.length);
    items.push(item);
  }
  return items;
}
