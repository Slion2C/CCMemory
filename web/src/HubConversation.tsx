import { useCallback, useEffect, useRef, useState } from "react";
import { ChevronDown, SquareTerminal, Terminal } from "lucide-react";
import type { Message } from "./api";
import { failure } from "./hubFailure";
import {
  buildConversationItems,
  summarizeToolCalls,
  type ConversationItem,
  type ToolCall,
} from "./hubConversationModel";
import {
  aggregateTurns,
  type ConversationTurn,
} from "./conversationModel";
import { emptyHubHistory, loadHubHistory, type HubHistoryWindow } from "./hubHistory";
import { isAbortError } from "./authView";
import ConversationActivity from "./ConversationActivity";
import HubComposer from "./HubComposer";
import type { TerminalInputApi, TerminalInputState } from "./LiveTerminal";
import {
  EMPTY_PENDING_MESSAGES,
  PENDING_MESSAGE_MAX_AGE_MS,
  canonicalUserAnchor,
  countCanonicalUserMessages,
  pruneExpiredPendingMessages,
  reconcilePendingMessages,
  type PendingHubMessage,
  type PendingMessagesUpdate,
  type PendingSendStart,
} from "./hubPendingMessages";
import ToolCard from "./ToolCard";

function timeLabel(time?: string): string {
  if (!time) return "";
  const parsed = new Date(time);
  return Number.isNaN(parsed.getTime()) ? "" : parsed.toLocaleTimeString();
}

function firstTextTime(items: ConversationItem[]): string | undefined {
  const text = items.find((item) => item.kind === "text");
  return text?.kind === "text" ? text.time : undefined;
}

function ToolGroup({ calls }: { calls: ToolCall[] }) {
  const [open, setOpen] = useState(false);
  const summary = summarizeToolCalls(calls);
  return (
    <section className="hub-tool-group" data-testid="hub-tool-group">
      <button
        type="button"
        className="hub-tool-group-head"
        aria-expanded={open}
        aria-label={`工具调用 ${summary.count} 次`}
        data-testid="hub-tool-toggle"
        onClick={() => setOpen((value) => !value)}
      >
        <SquareTerminal size={14} aria-hidden />
        <span className="hub-tool-group-count">
          工具调用 · {summary.count} 次
        </span>
        <span className="hub-tool-group-names">{summary.names}</span>
        {summary.errors > 0 && (
          <span className="hub-tool-state failed">{summary.errors} 失败</span>
        )}
        {summary.pending > 0 && (
          <span className="hub-tool-state running">
            {summary.pending} 运行中
          </span>
        )}
        <ChevronDown
          size={14}
          className={open ? "hub-tool-chevron expanded" : "hub-tool-chevron"}
          aria-hidden
        />
      </button>
      {open && (
        <div className="hub-tool-group-body" data-testid="hub-tool-group-body">
          {calls.map((call, index) => (
            <ToolCard
              key={call.callId ?? `${index}-${call.name}`}
              meta={call.meta}
              text={call.text}
              pending={call.pending}
            />
          ))}
        </div>
      )}
    </section>
  );
}

function AgentItem({ item }: { item: ConversationItem }) {
  if (item.kind === "text") {
    return <p className="chat-text">{item.text}</p>;
  }
  if (item.kind === "tools") {
    return <ToolGroup calls={item.calls} />;
  }
  if (item.kind === "card") {
    return <ToolCard meta={item.meta} text={item.text} />;
  }
  return null;
}

/** HubConversation renders canonical Hub history as an exchange. It never
 * merges the live projection: recovery/relay authority stays in the history
 * records, while the terminal remains the live surface. */
export default function HubConversation({
  id,
  count,
  running,
  runId,
  agentLabel,
  inputState,
  inputApi,
  onOpenTerminal,
  onStart,
  connectOnly = false,
  pending,
  onPendingChange,
}: {
  id: string;
  count: number;
  running: boolean;
  runId?: string;
  agentLabel: string;
  /** Session-level connect-only fact: no canonical history is uploaded. */
  connectOnly?: boolean;
  inputState?: TerminalInputState;
  inputApi?: TerminalInputApi | null;
  onOpenTerminal: () => void;
  /** Start a stopped session; the first prompt is queued and written once its
   * terminal reports an input API. */
  onStart?: () => void | Promise<unknown>;
  /** Local echoes of messages written to the terminal but not yet in canonical
   * history. Owned by the workspace so a tab switch keeps them. */
  pending?: PendingHubMessage[];
  onPendingChange?: (update: PendingMessagesUpdate) => void;
}) {
  const [messages, setMessages] = useState<Message[]>([]),
    [error, setError] = useState(""),
    [limit, setLimit] = useState(128);
  const [firstPrompt, setFirstPrompt] = useState("");
  const [queuedFirst, setQueuedFirst] = useState("");
  const firstSend = useRef(false);
  // Pending echo id for the first prompt, created before start so the operator
  // sees their message and an activity row while the Runner prepares.
  const firstQueuedID = useRef("");
  const scrollRef = useRef<HTMLDivElement>(null);
  const windowRef = useRef<HubHistoryWindow>(emptyHubHistory(id));
  // Follow new content only while the reader is already near the bottom.
  const followRef = useRef(true);
  const pendingMessages = pending ?? EMPTY_PENDING_MESSAGES;
  const updatePending = useCallback(
    (update: PendingMessagesUpdate) => {
      onPendingChange?.(update);
    },
    [onPendingChange],
  );

  useEffect(() => {
    setMessages([]);
    setLimit(128);
    setError("");
    windowRef.current = emptyHubHistory(id);
    followRef.current = true;
  }, [id]);

  const scrollToBottom = useCallback(() => {
    const element = scrollRef.current;
    if (element) element.scrollTop = element.scrollHeight;
  }, []);

  const turns: ConversationTurn<ConversationItem>[] = aggregateTurns(
    buildConversationItems(messages, running),
    (item) =>
      item.kind === "notice"
        ? ({ kind: "notice", text: item.text } as const)
        : item.kind === "text" && item.role === "user"
          ? ({ kind: "user" } as const)
          : ({ kind: "agent" } as const),
  );
  type Turn = Extract<ConversationTurn<ConversationItem>, { kind: "turn" }>;
  let lastTurn: Turn | undefined;
  for (let index = turns.length - 1; index >= 0; index -= 1) {
    const turn = turns[index];
    if (turn.kind === "turn") {
      lastTurn = turn;
      break;
    }
  }
  const pendingTool =
    lastTurn?.role === "agent" &&
    lastTurn.items.some(
      (item) => item.kind === "tools" && item.calls.some((call) => call.pending),
    );
  // The Hub view has no live turn state; a user turn without an Agent reply,
  // or a pending tool call, is the observable "still working" boundary.
  const waiting =
    running &&
    (pendingMessages.length > 0 || lastTurn?.role === "user" || pendingTool);
  // The first prompt is echoed and started before a run exists. While the
  // Runner prepares, there is no run state to explain the wait.
  const startingFirst = Boolean(queuedFirst) && !running;
  const showActivity = waiting || startingFirst;
  const activityLabel = startingFirst
    ? "正在启动…"
    : pendingTool
      ? "执行工具…"
      : "思考中…";

  // A paged window can slide while its length stays 128; follow the tail identity
  // rather than the array length so new messages still scroll into view.
  const tailKey = messages.length
    ? `${messages.at(-1)!.role}|${messages.at(-1)!.text}|${messages.at(-1)!.time ?? ""}`
    : "";
  useEffect(() => {
    if (followRef.current) scrollToBottom();
  }, [tailKey, pendingMessages.length, showActivity, scrollToBottom]);

  const handleSendStart = useCallback(
    (entry: PendingSendStart) => {
      const anchor = canonicalUserAnchor(messages);
      followRef.current = true;
      updatePending((current) => [
        ...current,
        {
          ...entry,
          baselineUserCount: countCanonicalUserMessages(messages),
          anchorText: anchor?.text,
          anchorTime: anchor?.time,
          status: "sending",
        },
      ]);
    },
    [messages, updatePending],
  );

  const handleSendResult = useCallback(
    (id: string, ok: boolean, finalText?: string) => {
      updatePending((current) =>
        ok
          ? current.map((item) =>
              item.id === id
                ? {
                    ...item,
                    status: "sent",
                    text: finalText?.trim() ? finalText : item.text,
                  }
                : item,
            )
          : current.filter((item) => item.id !== id),
      );
    },
    [updatePending],
  );

  // A stopped session accepts its first prompt before it has a terminal. Once
  // start brings the terminal input API up, write that queued sentence exactly
  // once (send itself acquires the input lock).
  useEffect(() => {
    if (!running || !inputApi || !queuedFirst || firstSend.current) return;
    firstSend.current = true;
    const id = firstQueuedID.current;
    void (async () => {
      try {
        const acquired = await inputApi.acquire();
        if (!acquired) {
          handleSendResult(id, false);
          setQueuedFirst("");
          setError("无法获取终端输入锁，请重试");
          return;
        }
        const result = await inputApi.send(queuedFirst);
        if (result.ok) {
          setQueuedFirst("");
          setFirstPrompt("");
          handleSendResult(id, true, queuedFirst);
        } else {
          setQueuedFirst("");
          setError(result.error || "发送失败");
          handleSendResult(id, false);
        }
      } finally {
        firstSend.current = false;
      }
    })();
  }, [running, inputApi, queuedFirst, handleSendResult]);

  const submitFirstPrompt = useCallback(() => {
    const text = firstPrompt.trim();
    if (!text || !onStart || queuedFirst) return;
    setError("");
    const id =
      typeof crypto !== "undefined" && crypto.randomUUID
        ? crypto.randomUUID()
        : `${Date.now()}-${Math.random()}`;
    firstQueuedID.current = id;
    handleSendStart({ id, text, sentAt: new Date().toISOString() });
    setQueuedFirst(text);
    void (async () => {
      try {
        const result = await onStart();
        // act("start") returns false when the Hub rejected the launch; remove
        // the echo immediately instead of leaving a message that never sent.
        if (result === false) {
          handleSendResult(id, false);
          setQueuedFirst("");
        }
      } catch {
        handleSendResult(id, false);
        setQueuedFirst("");
      }
    })();
  }, [firstPrompt, onStart, queuedFirst, handleSendStart, handleSendResult]);

  // Canonical history is the only authority: once a matching record arrives the
  // local echo is dropped, never kept beside a duplicate bubble.
  useEffect(() => {
    if (!pendingMessages.length) return;
    const next = reconcilePendingMessages(
      pendingMessages,
      messages,
      Date.now(),
    );
    if (next.length !== pendingMessages.length) updatePending(next);
  }, [messages, pendingMessages, updatePending]);

  // A timer-only command never produces a canonical record, so expiry cannot ride
  // on a history refresh. Prune at the earliest deadline and re-arm on change.
  useEffect(() => {
    if (!pendingMessages.length) return;
    const now = Date.now();
    const pruned = pruneExpiredPendingMessages(pendingMessages, now);
    if (pruned.length !== pendingMessages.length) {
      updatePending(pruned);
      return;
    }
    let earliest = Number.POSITIVE_INFINITY;
    for (const item of pendingMessages) {
      const sentAt = new Date(item.sentAt).getTime();
      if (Number.isFinite(sentAt)) earliest = Math.min(earliest, sentAt);
    }
    if (!Number.isFinite(earliest)) return;
    const delay = Math.max(250, earliest + PENDING_MESSAGE_MAX_AGE_MS - now + 50);
    const timer = window.setTimeout(() => {
      updatePending((current) =>
        pruneExpiredPendingMessages(current, Date.now()),
      );
    }, delay);
    return () => window.clearTimeout(timer);
  }, [pendingMessages, updatePending]);

  // The parent owns the "history" notification and passes the new record count
  // down. This component only fetches the incremental tail or, when the operator
  // grew the window, the earlier records; every request is abortable so a stale
  // page can never overwrite the current session.
  useEffect(() => {
    const controller = new AbortController();
    let cancelled = false;
    void loadHubHistory(
      id,
      count,
      limit,
      windowRef.current,
      controller.signal,
    )
      .then((next) => {
        if (cancelled) return;
        windowRef.current = next;
        setMessages(next.messages);
        setError("");
      })
      .catch((cause) => {
        if (cancelled || isAbortError(cause)) return;
        setError(failure(cause));
      });
    return () => {
      cancelled = true;
      controller.abort();
    };
  }, [id, count, limit]);

  return (
    <section className="hub-conversation" aria-label="对话">
      {running && (
        <div className="hub-conversation-note">
          <button type="button" onClick={onOpenTerminal}>
            <Terminal size={14} aria-hidden />
            正在运行 · 打开终端
          </button>
        </div>
      )}
      {error && (
        <p className="banner error" role="alert">
          {error}
        </p>
      )}
      {limit < count && (
        <button
          type="button"
          className="hub-conversation-more"
          onClick={() => setLimit((n) => n + 128)}
        >
          加载更早对话
        </button>
      )}
      <div
        className="hub-conversation-scroll"
        ref={scrollRef}
        onScroll={() => {
          const element = scrollRef.current;
          if (!element) return;
          followRef.current =
            element.scrollHeight - element.scrollTop - element.clientHeight <
            80;
        }}
      >
        {turns.map((turn, index) => {
          if (turn.kind === "notice") {
            return (
              <p className="hub-conversation-notice" key={`notice-${index}`}>
                {turn.text}
              </p>
            );
          }
          if (turn.role === "user") {
            return (
              <div className="hub-turn user" key={`user-${index}`}>
                <div className="hub-turn-bubble">
                  {turn.items.map((item, i) =>
                    item.kind === "text" ? (
                      <p className="chat-text" key={i}>
                        {item.text}
                      </p>
                    ) : null,
                  )}
                </div>
                <span className="hub-turn-meta">
                  你 · {timeLabel(firstTextTime(turn.items))}
                </span>
              </div>
            );
          }
          return (
            <div className="hub-turn agent" key={`agent-${index}`}>
              <div className="hub-turn-avatar" aria-hidden>
                A
              </div>
              <div className="hub-turn-main">
                <div className="hub-turn-head">
                  <strong>{agentLabel}</strong>
                  <span className="hub-turn-meta">
                    {timeLabel(firstTextTime(turn.items))}
                  </span>
                </div>
                <div className="hub-turn-body">
                  {turn.items.map((item, i) => (
                    <AgentItem item={item} key={i} />
                  ))}
                </div>
              </div>
            </div>
          );
        })}
        {pendingMessages.map((item) => (
          <div
            className="hub-turn user pending"
            key={item.id}
            data-testid="hub-pending-turn"
            data-status={item.status}
          >
            <div className="hub-turn-bubble">
              {item.text
                .replace(/\r\n?/g, "\n")
                .split("\n")
                .map((line, index) => (
                  <p className="chat-text" key={index}>
                    {line}
                  </p>
                ))}
            </div>
            <span className="hub-turn-meta">
              你 ·{" "}
              {item.status === "sending"
                ? "发送中…"
                : `已发送到终端，等待同步…${item.sentAt ? ` · ${timeLabel(item.sentAt)}` : ""}`}
            </span>
          </div>
        ))}
        {showActivity && (
          <ConversationActivity
            label={activityLabel}
            agentLabel={agentLabel}
            testId="hub-activity"
          />
        )}
        {!turns.length && !pendingMessages.length && !error && (
          <div
            className={
              connectOnly
                ? "hub-conversation-empty connect-only"
                : "hub-conversation-empty"
            }
            data-testid={
              connectOnly ? "hub-connect-only-notice" : "hub-conversation-empty"
            }
          >
            {connectOnly ? (
              <>
                <p>
                  <strong>仅连接模式</strong>
                  ：此会话只通过实时终端控制，不向 Hub
                  上传对话历史与检查点。
                </p>
                <p>
                  旧历史仍存在于 Hub（如有），后续产生的对话不会同步到此处。
                </p>
                <button type="button" onClick={onOpenTerminal}>
                  <Terminal size={14} aria-hidden />
                  切换到终端
                </button>
              </>
            ) : (
              <>
                <p>目前尚无信息，请输入开始。</p>
                <p className="hub-conversation-empty-hint">
                  在下方输入第一句话即可开始，无需先打开终端或手动获取输入锁。
                </p>
              </>
            )}
          </div>
        )}
      </div>
      {running && inputState ? (
        <HubComposer
          state={inputState}
          api={inputApi ?? null}
          sessionId={id}
          runId={runId}
          empty={!turns.length && !pendingMessages.length}
          onOpenTerminal={onOpenTerminal}
          onSendStart={handleSendStart}
          onSendResult={handleSendResult}
        />
      ) : !connectOnly && onStart ? (
        <div className="hub-composer" data-testid="hub-first-prompt">
          <div className="hub-composer-row">
            <textarea
              rows={2}
              value={firstPrompt}
              disabled={Boolean(queuedFirst)}
              placeholder="输入第一句话，发送后启动会话"
              onChange={(event) => setFirstPrompt(event.target.value)}
              onKeyDown={(event) => {
                if (event.key === "Enter" && !event.shiftKey) {
                  event.preventDefault();
                  submitFirstPrompt();
                }
              }}
            />
            <button
              type="button"
              className="primary hub-composer-send"
              data-testid="hub-first-prompt-send"
              disabled={Boolean(queuedFirst) || !firstPrompt.trim()}
              onClick={submitFirstPrompt}
            >
              启动并发送
            </button>
          </div>
          <p className="hub-composer-hint">
            {queuedFirst
              ? "正在启动会话并发送…"
              : "会话未运行；发送会启动会话并把这句话写入终端。"}
          </p>
        </div>
      ) : null}
    </section>
  );
}
