import type { Message, StructuredMeta } from "./api";

export type ToolChatItem = {
  kind: "tool";
  meta: StructuredMeta;
  text: string;
  time?: string;
  pending: boolean;
  resultKnown: boolean;
  viewKey?: string;
};
export type ChatItem = (
  | { kind: "text"; role: string; text: string; time?: string }
  | { kind: "notice"; text: string; time?: string }
  | ToolChatItem
  | {
      kind: "execution_group";
      tools: ToolChatItem[];
      pending: boolean;
      isError: boolean;
    }
) & { viewKey?: string };

export const roleLabels: Record<string, string> = {
  user: "你",
  assistant: "Agent",
  system: "系统信息",
};

/** Only a whole, known platform envelope is system information. Ordinary user
 * prose containing tags, environment variables or shell commands stays prose. */
export function isPlatformEnvelope(text: string): boolean {
  return /^\s*<(environment_context|environment_details|system-reminder)>[\s\S]*<\/\1>\s*$/.test(
    text,
  );
}

const standalone = (meta: StructuredMeta) =>
  ["plan", "question", "approval_request"].includes(meta.kind);

/** Pair results only within an uninterrupted execution segment. A visible
 * conversation/plan/question boundary must never move a later result backwards.
 * Missing historical results aren't proof that old tools are still running. */
export function groupMessages(
  messages: readonly Message[],
  running = false,
): ChatItem[] {
  const linear: Exclude<ChatItem, { kind: "execution_group" }>[] = [];
  const byCall = new Map<string, ToolChatItem>();
  const unresolved = new Set<ToolChatItem>();
  for (const message of messages) {
    const meta = message.meta;
    if (
      meta &&
      ![
        "text",
        "system_notice",
        "tool_call",
        "tool_result",
        "plan",
        "question",
        "approval_request",
      ].includes(meta.kind)
    ) {
      byCall.clear();
      unresolved.clear();
      linear.push({
        kind: "text",
        role: "unknown",
        viewKey: message.viewKey,
        text: message.text || meta.summary || "未识别的结构化消息",
        time: message.time,
      });
      continue;
    }
    if (!meta || meta.kind === "text" || meta.kind === "system_notice") {
      const text = message.text || meta?.summary || "";
      if (!text) continue;
      byCall.clear();
      unresolved.clear();
      if (
        message.role === "system" ||
        meta?.kind === "system_notice" ||
        (message.role === "user" && isPlatformEnvelope(message.text))
      ) {
        linear.push({
          kind: "notice",
          text,
          time: message.time,
          viewKey: message.viewKey,
        });
      } else {
        linear.push({
          kind: "text",
          role: message.role,
          viewKey: message.viewKey,
          text: message.text,
          time: message.time,
        });
      }
      continue;
    }
    if (meta.kind === "tool_result") {
      const call = meta.callId ? byCall.get(meta.callId) : undefined;
      if (call) {
        call.text = [call.text, message.text].filter(Boolean).join("\n");
        call.meta = {
          ...call.meta,
          isError: call.meta.isError || meta.isError,
          bodyOmitted: call.meta.bodyOmitted || meta.bodyOmitted,
          files: call.meta.files?.length ? call.meta.files : meta.files,
        };
        call.resultKnown = true;
        unresolved.delete(call);
        byCall.delete(meta.callId!);
        continue;
      }
    }
    if (standalone(meta)) {
      byCall.clear();
      unresolved.clear();
    }
    const tool: ToolChatItem = {
      kind: "tool",
      viewKey: message.viewKey,
      meta:
        meta.kind === "tool_result"
          ? {
              ...meta,
              kind: "tool_call",
              toolName: meta.toolName || "工具结果",
            }
          : { ...meta },
      text: message.text,
      time: message.time,
      pending: false,
      resultKnown: meta.kind === "tool_result",
    };
    linear.push(tool);
    if (meta.callId && meta.kind !== "tool_result")
      byCall.set(meta.callId, tool);
    if (meta.kind === "tool_call") unresolved.add(tool);
  }
  if (running) for (const tool of unresolved) tool.pending = !tool.meta.isError;
  const grouped: ChatItem[] = [];
  for (const item of linear) {
    if (item.kind !== "tool" || standalone(item.meta)) {
      grouped.push(item);
      continue;
    }
    const previous = grouped.at(-1);
    if (previous?.kind === "execution_group") {
      previous.tools.push(item);
      previous.pending ||= item.pending;
      previous.isError ||= !!item.meta.isError;
    } else {
      grouped.push({
        kind: "execution_group",
        viewKey: item.viewKey,
        tools: [item],
        pending: item.pending,
        isError: !!item.meta.isError,
      });
    }
  }
  return grouped;
}
