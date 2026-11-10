import { useCallback, useEffect, useRef, useState } from "react";

import { liveItems, type LivePage, type LiveProjectionRecord, type Message, type StructuredMeta } from "./api";
import { groupMessages, roleLabels } from "./chatItems";
import ToolCard from "./ToolCard";

const PAGE = 50;

/**
 * HubChatView renders a remote session the way the local chat view renders the
 * terminal: projection records become message bubbles and tool cards. It reads
 * only the typed projection the Runner already uploads, so it never claims
 * canonical history and works while the source Runner is offline.
 *
 * The records are paged forward; a projection record may hold several messages,
 * so the flattened list is appended in order and the cursor never regresses.
 */
export default function HubChatView({ lineageId }: { lineageId: string }) {
  const [messages, setMessages] = useState<Message[]>([]);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [hasMore, setHasMore] = useState(false);

  const cursor = useRef(0);
  const busyRef = useRef(false);
  const hasMoreRef = useRef(false);
  const token = useRef(0);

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
    hasMoreRef.current = false;
    busyRef.current = false;
    setMessages([]);
    setHasMore(false);
    setError("");
    setLoading(true);
    void (async () => {
      const page = await fetchPage(0, id);
      if (token.current !== id) return;
      setLoading(false);
      if (page) apply(page);
    })();
    return () => {
      token.current++;
    };
  }, [fetchPage, apply]);

  const loadMore = async () => {
    if (busyRef.current || !hasMoreRef.current) return;
    busyRef.current = true;
    setBusy(true);
    const id = token.current;
    const page = await fetchPage(cursor.current, id);
    if (token.current === id && page) apply(page);
    busyRef.current = false;
    setBusy(false);
  };

  const items = groupMessages(messages, false);

  return (
    <div className="chat-view hub-chat" data-testid="hub-chat-view">
      <div className="chat-scroll">
        <p className="chat-hint">
          这里只显示 Runner 上传的脱敏投影，用于阅读；不推进规范历史，也不能在此输入。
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
    </div>
  );
}
