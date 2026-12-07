import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ArrowDown, ShieldAlert } from "lucide-react";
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
import ConversationActivity from "./ConversationActivity";
import {
  aggregateTurns,
  findToolCall,
  indexToolCall,
  mergePairedToolResult,
} from "./conversationModel";
import ToolCard from "./ToolCard";

type Props = {
  session: Session;
  launch?: Launch;
  /** Panel-level activity so the header and composer agree before a frame. */
  activity?: TurnState;
  active?: boolean;
  onSwitchToTerminal: () => void;
  /** Start the catalog session's terminal from the chat page. */
  onStart?: () => Promise<unknown> | void;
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

function isBlocks(
  value: StreamMessage[] | undefined,
): value is StreamMessage[] {
  return Array.isArray(value);
}

/**
 * groupMessages pairs a tool call with the result that carries its callId, so
 * one card shows the invocation and its outcome instead of two unrelated rows.
 * A call without a result stays pending; an unmatched result becomes its own
 * card rather than being dropped. Pairing itself is shared with the Hub view.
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
      const index = findToolCall(byCall, meta);
      const current = index === undefined ? undefined : items[index];
      if (index !== undefined && current?.kind === "tool") {
        const paired = mergePairedToolResult(current, {
          text: message.text,
          meta,
        });
        items[index] = {
          ...current,
          pending: false,
          text: paired.text,
          meta: paired.meta,
        };
        continue;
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
    indexToolCall(byCall, meta.callId, items.length);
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
  onStart,
}: Props) {
  const [messages, setMessages] = useState<StreamMessage[]>([]);
  const [turnState, setTurnState] = useState<TurnState | undefined>();
  const [connected, setConnected] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [follow, setFollow] = useState(true);

  const scrollRef = useRef<HTMLDivElement>(null);
  const endRef = useRef<HTMLDivElement>(null);
  const effectiveActivity = turnState ?? activity;
  const activeLabel =
    effectiveActivity === "running_tool"
      ? "执行工具…"
      : effectiveActivity === "thinking"
        ? "思考中…"
        : "";

  useEffect(() => {
    setMessages([]);
    setTurnState(undefined);
    setError("");
    setNotice("");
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
  }, [messages, follow, active, activeLabel]);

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
  const awaitingApproval = effectiveActivity === "awaiting_approval";

  return (
    <div className="chat-view" data-testid="chat-view">
      <div
        className="chat-scroll"
        ref={scrollRef}
        onScroll={onScroll}
        data-testid="chat-scroll"
      >
        {notice && <p className="chat-notice">{notice}</p>}
        {items.length === 0 ? (
          <div className="hub-conversation-empty" data-testid="chat-empty">
            {connected ? (
              <>
                <p>目前尚无信息，请输入开始。</p>
                <p className="hub-conversation-empty-hint">
                  在下方输入第一句话即可开始。
                </p>
              </>
            ) : (
              <p>正在连接会话流…</p>
            )}
          </div>
        ) : (
          aggregateTurns(items, (item) =>
            item.kind === "notice"
              ? ({ kind: "notice", text: item.text } as const)
              : item.kind === "text" && item.role === "user"
                ? ({ kind: "user" } as const)
                : ({ kind: "agent" } as const),
          ).map((block, index) => {
            if (block.kind === "notice") {
              return (
                <p
                  key={`notice-${index}`}
                  className="hub-conversation-notice"
                  data-testid="chat-notice"
                >
                  {block.text}
                </p>
              );
            }
            const turn = block;
            if (turn.role === "user") {
              const first = turn.items.find(
                (item): item is TextItem => item.kind === "text",
              );
              return (
                <div className="hub-turn user" key={`user-${index}`}>
                  <div className="hub-turn-bubble">
                    {turn.items.map((item, itemIndex) =>
                      item.kind === "text" ? (
                        <p
                          className="chat-text"
                          data-testid="chat-message"
                          aria-label="我"
                          key={itemIndex}
                        >
                          {item.text}
                        </p>
                      ) : null,
                    )}
                  </div>
                  <span className="hub-turn-meta">
                    你 ·{" "}
                    {first?.time ? first.time.slice(11, 16) : ""}
                  </span>
                </div>
              );
            }
            const firstText = turn.items.find(
              (item): item is TextItem => item.kind === "text",
            );
            return (
              <div className="hub-turn agent" key={`agent-${index}`}>
                <div className="hub-turn-avatar" aria-hidden>
                  A
                </div>
                <div className="hub-turn-main">
                  <div className="hub-turn-head">
                    <strong>Agent</strong>
                    <span className="hub-turn-meta">
                      {firstText?.time ? firstText.time.slice(11, 16) : ""}
                    </span>
                  </div>
                  <div className="hub-turn-body">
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
                        <p
                          className="chat-text"
                          data-testid="chat-message"
                          aria-label="Agent"
                          key={itemIndex}
                        >
                          {item.text}
                        </p>
                      );
                    })}
                  </div>
                </div>
              </div>
            );
          })
        )}
        {activeLabel && (
          <ConversationActivity label={activeLabel} testId="chat-activity-row" />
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
        onStart={onStart}
      />
    </div>
  );
}
