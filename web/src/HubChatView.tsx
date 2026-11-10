import { useCallback, useEffect, useRef, useState } from "react";

import { api, liveItems, type LivePage, type LiveProjectionRecord, type Message, type StructuredMeta } from "./api";
import ChatComposer from "./ChatComposer";
import { groupMessages, roleLabels } from "./chatItems";
import ToolCard from "./ToolCard";

const PAGE = 50;

/**
 * HubChatView renders a remote session the way the local chat view renders the
 * terminal: projection records become message bubbles and tool cards. It reads
 * only the typed projection the Runner already uploads, so it never claims
 * canonical history and can still display uploaded replies while the Runner is offline.
 * Input is separately forwarded to the current run's worker through the Hub relay.
 *
 * The records are paged forward; a projection record may hold several messages,
 * so the flattened list is appended in order and the cursor never regresses.
 */
type Props = {
  lineageId: string;
  run?: { id: string; state: string };
  runnerOnline: boolean;
  onSwitchToTerminal: () => void;
};

export default function HubChatView({ lineageId, run, runnerOnline, onSwitchToTerminal }: Props) {
  const [messages, setMessages] = useState<Message[]>([]);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [hasMore, setHasMore] = useState(false);

  const cursor = useRef(0);
  const busyRef = useRef(false);
  const hasMoreRef = useRef(false);
  const token = useRef(0);
  const seen = useRef(new Set<number>());

  const flatten = (record: LiveProjectionRecord): Message[] => {
    if (record.omitted) return [];
    return record.messages
      .filter((message) => message.text)
      .map((message) => ({
        role: (["user", "assistant", "tool", "system"].includes(message.role)
          ? message.role
          : "assistant") as Message["role"],
        text: message.text,
        time: message.timestamp,
        meta: message.meta ?? (message.kind ? ({ kind: message.kind } as StructuredMeta) : undefined),
      }));
  };

  const apply = useCallback((page: LivePage) => {
    const batch: Message[] = [];
    for (const item of page.items) {
      if (seen.current.has(item.seq)) continue;
      seen.current.add(item.seq);
      if (item.projection) batch.push(...flatten(item.projection));
    }
    if (batch.length) setMessages((current) => current.concat(batch));
    cursor.current = Math.max(cursor.current, page.next);
    hasMoreRef.current = page.hasMore;
    setHasMore(page.hasMore);
  }, []);

  const fetchPage = useCallback(
    async (after: number, id: number): Promise<LivePage | null> => {
      try {
        const page = await liveItems(lineageId, "projection", after, PAGE);
        return token.current === id ? page : null;
      } catch (cause) {
        if (token.current === id) {
          setError(cause instanceof Error ? cause.message : String(cause));
        }
        return null;
      }
    },
    [lineageId],
  );

  useEffect(() => {
    const id = ++token.current;
    cursor.current = 0;
    seen.current = new Set();
    hasMoreRef.current = false;
    busyRef.current = true;
    setMessages([]);
    setHasMore(false);
    setError("");
    setLoading(true);
    void (async () => {
      const page = await fetchPage(0, id);
      if (token.current !== id) return;
      setLoading(false);
      if (page) apply(page);
      busyRef.current = false;
    })();
    const interval = window.setInterval(async () => {
      if (busyRef.current || token.current !== id) return;
      busyRef.current = true;
      const page = await fetchPage(cursor.current, id);
      if (token.current !== id) return;
      if (page) {
        apply(page);
        setError("");
      }
      busyRef.current = false;
    }, 2000);
    return () => {
      window.clearInterval(interval);
      token.current++;
    };
  }, [fetchPage, apply]);

  const loadMore = async () => {
    if (busyRef.current || !hasMoreRef.current) return;
    busyRef.current = true;
    setBusy(true);
    const id = token.current;
    const page = await fetchPage(cursor.current, id);
    if (token.current !== id) return;
    if (page) apply(page);
    busyRef.current = false;
    setBusy(false);
  };

  const items = groupMessages(messages, false);

  return (
    <div className="chat-view hub-chat" data-testid="hub-chat-view">
      <div className="chat-scroll">
        <p className="chat-hint">
          消息发送到当前 Runner 的同一个终端。回复来自脱敏投影，会随 Runner 同步更新。
        </p>
        {error && <p className="chat-notice error">{error}</p>}
        {loading ? (
          <p className="chat-empty">正在读取投影…</p>
        ) : items.length === 0 ? (
          <p className="chat-empty" data-testid="hub-chat-empty">
            还没有可显示的投影内容。Runner 上传投影后这里会自动出现对话。
          </p>
        ) : (
          items.map((item, index) => {
            if (item.kind === "notice") {
              return (
                <p key={index} className="chat-divider">
                  {item.text}
                </p>
              );
            }
            if (item.kind === "tool") {
              return (
                <ToolCard
                  key={item.meta.callId ?? `tool-${index}`}
                  meta={item.meta}
                  text={item.text}
                  pending={item.pending}
                />
              );
            }
            return (
              <article
                key={index}
                className={`chat-message ${item.role}`}
                data-testid="hub-chat-message"
              >
                <header>
                  <span className="chat-role">{roleLabels[item.role] ?? item.role}</span>
                  {item.time && <time className="chat-time">{item.time.slice(11, 16)}</time>}
                </header>
                <p className="chat-text">{item.text}</p>
              </article>
            );
          })
        )}
        {hasMore && (
          <button type="button" className="chat-more" onClick={loadMore} disabled={busy}>
            {busy ? "正在加载…" : "加载更多投影"}
          </button>
        )}
      </div>
      <ChatComposer
        key={`${lineageId}:${run?.id ?? "none"}`}
        launch={run ? { id: run.id, status: runnerOnline && ["running", "initializing"].includes(run.state) ? "running" : "exited" } : undefined}
        readonlyReason={!runnerOnline ? "Runner 当前离线，暂时不能发送。" : "请先在所选 Runner 启动会话，运行后即可发送。"}
        onSwitchToTerminal={onSwitchToTerminal}
        showInterrupt
        statusLabel="已连接 Runner · 发送时检查终端状态"
        sendInput={(input) => api<{ ok: boolean }>(
          `/hub/executions/${encodeURIComponent(lineageId)}/chat-input`,
          "POST",
          { ...input, runId: run?.id },
        )}
      />
    </div>
  );
}
