import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ArrowDown, ShieldAlert, Terminal } from "lucide-react";
import {
  checkStreamAuthentication,
  sessionStreamUrl,
  type Launch,
  type Session,
  type StreamFrame,
  type StreamMessage,
  type StructuredMeta,
  type TurnState,
} from "./api";
import { sessionCurrent, sessionEpoch, sessionSignal } from "./authView";
import ChatComposer from "./ChatComposer";
import ToolCard from "./ToolCard";

type Props = {
  session: Session;
  launch?: Launch;
  /** Panel-level activity so the header and composer agree before a frame. */
  activity?: TurnState;
  active?: boolean;
  onSwitchToTerminal: () => void;
};

type ChatItem =
  | { kind: "text"; role: string; text: string; time?: string }
  | { kind: "notice"; text: string }
  | {
      kind: "tool";
      meta: StructuredMeta;
      text: string;
      time?: string;
      pending: boolean;
    };

type TextItem = Extract<ChatItem, { kind: "text" }>;

type ConversationTurn = {
  role: "user" | "agent";
  items: ChatItem[];
};

type ConversationBlock =
  { kind: "notice"; text: string } | { kind: "turn"; turn: ConversationTurn };

/** Groups consecutive assistant text and tool blocks into one visible turn so
 * the transcript reads as an exchange instead of a flat log. */
function groupTurns(items: ChatItem[]): ConversationBlock[] {
  const blocks: ConversationBlock[] = [];
  for (const item of items) {
    if (item.kind === "notice") {
      blocks.push({ kind: "notice", text: item.text });
      continue;
    }
    if (item.kind === "text" && item.role === "user") {
      blocks.push({
        kind: "turn",
        turn: { role: "user", items: [item] },
      });
      continue;
    }
    const last = blocks.at(-1);
    if (last?.kind === "turn" && last.turn.role === "agent") {
      last.turn.items.push(item);
    } else {
      blocks.push({
        kind: "turn",
        turn: { role: "agent", items: [item] },
      });
    }
  }
  return blocks;
}

function isBlocks(
  value: StreamMessage[] | undefined,
): value is StreamMessage[] {
  return Array.isArray(value);
}

/**
 * groupMessages pairs a tool call with the result that carries its callId, so
 * one card shows the invocation and its outcome instead of two unrelated rows.
 * A call without a result stays pending; an unmatched result becomes its own
 * card rather than being dropped.
 */
function groupMessages(
  messages: StreamMessage[],
  running: boolean,
): ChatItem[] {
  const items: ChatItem[] = [];
  const byCall = new Map<string, number>();
  for (const message of messages) {
    const meta = message.meta;
    if (!meta) {
      if (!message.text) continue;
      if (message.role === "system") {
        items.push({ kind: "notice", text: message.text });
        continue;
      }
      items.push({
        kind: "text",
        role: message.role,
        text: message.text,
        time: message.timestamp,
      });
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
              files: current.meta.files?.length
                ? current.meta.files
                : meta.files,
            },
          };
          continue;
        }
      }
      items.push({
        kind: "tool",
        meta: {
          ...meta,
          kind: "tool_call",
          toolName: meta.toolName || "工具结果",
        },
        text: message.text,
        time: message.timestamp,
        pending: false,
      });
      continue;
    }
    const item: ChatItem = {
      kind: "tool",
      meta,
      text: message.text,
      time: message.timestamp,
      pending: meta.kind === "tool_call" && running,
    };
    if (meta.callId) byCall.set(meta.callId, items.length);
    items.push(item);
  }
  return items;
}

/**
 * ChatView is the structured view of the session already running in the
 * terminal. It reads the live transcript stream and never starts a second
 * Agent: closing it, or switching to the terminal tab, leaves the TUI exactly
 * where it was.
 */
export default function ChatView({
  session,
  launch,
  activity,
  active = true,
  onSwitchToTerminal,
}: Props) {
  const [messages, setMessages] = useState<StreamMessage[]>([]);
  const [turnState, setTurnState] = useState<TurnState | undefined>();
  const [connected, setConnected] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [hasOlder, setHasOlder] = useState(false);
  const [follow, setFollow] = useState(true);

  const scrollRef = useRef<HTMLDivElement>(null);
  const endRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    setMessages([]);
    setTurnState(undefined);
    setError("");
    setNotice("");
    setHasOlder(false);
    setFollow(true);

    setConnected(false);
    const epoch = sessionEpoch();
    const authSignal = sessionSignal();
    let disposed = false;
    const current = () =>
      !disposed && !authSignal.aborted && sessionCurrent(epoch);
    const source = new EventSource(sessionStreamUrl(session.key));
    const stop = () => {
      source.close();
      setConnected(false);
      setMessages([]);
    };
    authSignal.addEventListener("abort", stop, { once: true });
    const handle = (event: MessageEvent<string>) => {
      if (!current()) return;
      let frame: StreamFrame;
      try {
        frame = JSON.parse(event.data) as StreamFrame;
      } catch {
        return;
      }
      if (!isBlocks(frame.messages)) return;
      if (event.type === "append") {
        setMessages((current) => [...current, ...frame.messages]);
      } else {
        // Each EventSource reconnect opens a new server cursor. Its backlog
        // replaces our window; appending it would duplicate the entire chat.
        setMessages(frame.messages);
        setNotice(
          event.type === "reset" ? (frame.reason ?? "会话文件已重建") : "",
        );
        setHasOlder(Boolean(frame.hasOlder));
      }
      if (frame.turnState !== undefined)
        setTurnState(frame.turnState as TurnState);
      setError("");
    };
    const backlog = (event: MessageEvent<string>) => {
      handle(event);
      setNotice("");
    };
    const append = (event: MessageEvent<string>) => handle(event);
    const reset = (event: MessageEvent<string>) => handle(event);
    source.addEventListener("backlog", backlog as EventListener);
    source.addEventListener("append", append as EventListener);
    source.addEventListener("reset", reset as EventListener);
    source.onopen = () => {
      if (!current()) return;
      setConnected(true);
      setError("");
    };
    source.onerror = () => {
      if (!current()) return;
      setConnected(false);
      setError("会话流已断开，正在尝试重连…");
      void checkStreamAuthentication()
        .then((allowed) => {
          if (!allowed && current()) stop();
        })
        .catch(() => {
          /* A network failure is not an authentication verdict. */
        });
    };
    return () => {
      disposed = true;
      authSignal.removeEventListener("abort", stop);
      source.close();
    };
  }, [session.key]);

  // Follow the newest message unless the reader scrolled up.
  useEffect(() => {
    if (!follow || !active) return;
    endRef.current?.scrollIntoView({ block: "end" });
  }, [messages, follow, active]);

  const onScroll = useCallback(() => {
    const element = scrollRef.current;
    if (!element) return;
    const distance =
      element.scrollHeight - element.scrollTop - element.clientHeight;
    setFollow(distance < 80);
  }, []);

  const running = turnState === "running_tool" || turnState === "thinking";
  const items = useMemo(
    () => groupMessages(messages, running),
    [messages, running],
  );
  const effectiveActivity = turnState ?? activity;
  const awaitingApproval = effectiveActivity === "awaiting_approval";

  return (
    <div className="chat-view" data-testid="chat-view">
      <div
        className="chat-scroll"
        ref={scrollRef}
        onScroll={onScroll}
        data-testid="chat-scroll"
      >
        {hasOlder && (
          <p className="chat-hint">
            这里显示的是最新一段对话；更早的内容在「历史」中继续翻页。
          </p>
        )}
        {notice && <p className="chat-notice">{notice}</p>}
        {items.length === 0 ? (
          <div className="chat-empty" data-testid="chat-empty">
            <strong>
              {connected ? "开始与 Agent 对话" : "正在连接会话流…"}
            </strong>
            <span>
              {connected
                ? "Agent 的输出会按回合显示在这里，工具调用折叠在对应回合内。"
                : "正在读取这个会话的实时记录。"}
            </span>
          </div>
        ) : (
          groupTurns(items).map((block, index) => {
            if (block.kind === "notice") {
              return (
                <p
                  key={`notice-${index}`}
                  className="chat-divider"
                  data-testid="chat-notice"
                >
                  {block.text}
                </p>
              );
            }
            const { turn } = block;
            if (turn.role === "user") {
              return (
                <div className="chat-turn user" key={`user-${index}`}>
                  {turn.items.map((item, itemIndex) => {
                    if (item.kind !== "text") return null;
                    return (
                      <article
                        className="chat-message user"
                        data-testid="chat-message"
                        aria-label="我"
                        key={itemIndex}
                        title={item.time}
                      >
                        <p className="chat-text">{item.text}</p>
                        {item.time && (
                          <time className="chat-time" dateTime={item.time}>
                            {item.time.slice(11, 16)}
                          </time>
                        )}
                      </article>
                    );
                  })}
                </div>
              );
            }
            const firstText = turn.items.find(
              (item): item is TextItem => item.kind === "text",
            );
            return (
              <div className="chat-turn agent" key={`agent-${index}`}>
                <span className="chat-avatar" aria-hidden>
                  <Terminal size={13} />
                </span>
                <div className="chat-turn-main">
                  <div className="chat-turn-head">
                    <strong>Agent</strong>
                    {firstText?.time && (
                      <time className="chat-time" dateTime={firstText.time}>
                        {firstText.time.slice(11, 16)}
                      </time>
                    )}
                  </div>
                  <div className="chat-turn-body">
                    {turn.items.map((item, itemIndex) => {
                      if (item.kind === "tool") {
                        return (
                          <ToolCard
                            key={item.meta.callId ?? `tool-${itemIndex}`}
                            meta={item.meta}
                            text={item.text}
                            pending={item.pending}
                          />
                        );
                      }
                      return (
                        <article
                          className="chat-message assistant"
                          data-testid="chat-message"
                          aria-label="Agent"
                          key={itemIndex}
                        >
                          <p className="chat-text">{item.text}</p>
                        </article>
                      );
                    })}
                  </div>
                </div>
              </div>
            );
          })
        )}
        <div ref={endRef} />
      </div>

      {!follow && (
        <button
          type="button"
          className="chat-jump"
          data-testid="chat-jump"
          onClick={() => {
            setFollow(true);
            endRef.current?.scrollIntoView({ block: "end" });
          }}
        >
          <ArrowDown size={14} aria-hidden />
          回到最新
        </button>
      )}

      {awaitingApproval && (
        <div
          className="chat-approval-banner"
          role="status"
          data-testid="chat-approval-banner"
        >
          <ShieldAlert size={16} aria-hidden />
          <span>Agent 正在终端等待权限确认。</span>
          <button
            type="button"
            onClick={onSwitchToTerminal}
            data-testid="chat-approval-switch"
          >
            切到终端处理审批
          </button>
        </div>
      )}

      {error && (
        <p
          className="banner error"
          role="alert"
          data-testid="chat-stream-error"
        >
          {error}
        </p>
      )}

      <ChatComposer
        launch={
          launch?.key === session.key &&
          (!launch.nativeSessionId || launch.nativeSessionId === session.id)
            ? launch
            : undefined
        }
        sessionKey={session.key}
        activity={effectiveActivity}
        onSwitchToTerminal={onSwitchToTerminal}
      />
    </div>
  );
}
