import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
} from "react";
import {
  ApiError,
  api,
  type History,
  type Message,
  type Session,
  type SyncState,
} from "./api";

const roleNames: Record<Message["role"], string> = {
  user: "你",
  assistant: "助手",
  tool: "工具",
  system: "系统",
};

function formatStamp(value?: string): string {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
}

function reason(cause: unknown): string {
  return cause instanceof Error ? cause.message : String(cause);
}

type Props = {
  session: Session;
};

/**
 * Read-only conversation view, embedded in the session panel's 历史 tab. It
 * loads the newest page first and walks backwards by byte cursor; old pages are
 * prepended without moving the content the user is currently reading.
 *
 * The test ids (history-panel/history-body/history-message/history-text/
 * load-older/history-notice) are the same as the former drawer so the paging,
 * 409-reset, thinking-filter and scroll-anchoring contracts stay pinned.
 */
export default function HistoryView({ session }: Props) {
  const [messages, setMessages] = useState<Message[]>([]);
  const [warnings, setWarnings] = useState<string[]>([]);
  const [cursor, setCursor] = useState(0);
  const [hasMore, setHasMore] = useState(false);
  const [loading, setLoading] = useState(true);
  const [loadingOlder, setLoadingOlder] = useState(false);
  const [notice, setNotice] = useState("");
  const [error, setError] = useState("");
  const [syncState, setSyncState] = useState<SyncState>();

  const bodyRef = useRef<HTMLDivElement>(null);
  const messagesRef = useRef(messages);
  messagesRef.current = messages;
  const keepScroll = useRef<{ height: number; top: number } | null>(null);
  const scrollToEnd = useRef(true);
  const request = useRef(0);
  const keyRef = useRef(session.key);
  keyRef.current = session.key;

  const loadLatest = useCallback(async () => {
    const id = ++request.current;
    setMessages([]);
    setWarnings([]);
    setCursor(0);
    setHasMore(false);
    setLoading(true);
    setLoadingOlder(false);
    setError("");
    setNotice("");
    setSyncState(undefined);
    scrollToEnd.current = true;
    try {
      const page = await api<History>(`/sessions/${session.key}/history`);
      if (request.current !== id) return;
      setMessages(page.messages);
      setWarnings(page.warnings);
      setCursor(page.before);
      setHasMore(page.hasMore);
      setSyncState(page.syncState ?? page.syncBoundary);
    } catch (cause) {
      if (request.current !== id) return;
      setError("无法读取对话历史：" + reason(cause));
    } finally {
      if (request.current === id) setLoading(false);
    }
  }, [session.key]);

  useEffect(() => {
    void loadLatest();
  }, [loadLatest]);

  useEffect(() => {
    // Foreground/reconnect invalidations must not discard already loaded older
    // pages when the native history has not changed.
    const reload = async () => {
      const id = request.current;
      try {
        const page = await api<History>(`/sessions/${session.key}/history`);
        if (request.current !== id || keyRef.current !== session.key) return;
        setSyncState(page.syncState ?? page.syncBoundary);
        const current = messagesRef.current;
        if (!current.length) return;
        const tail = current.slice(
          Math.max(0, current.length - page.messages.length),
        );
        if (JSON.stringify(tail) === JSON.stringify(page.messages)) return;
        for (
          let overlap = Math.min(current.length, page.messages.length);
          overlap > 0;
          overlap--
        ) {
          if (
            JSON.stringify(current.slice(-overlap)) ===
            JSON.stringify(page.messages.slice(0, overlap))
          ) {
            setMessages([...current, ...page.messages.slice(overlap)]);
            return;
          }
        }
        // Replacement/truncation must retain the visible pagination control;
        // the next explicit page load performs the cursor reset and notice.
      } catch {
        /* Keep the current page; explicit loads report errors. */
      }
    };
    window.addEventListener("agentrepo-history-event", reload);
    return () => window.removeEventListener("agentrepo-history-event", reload);
  }, [loadLatest]);

  useLayoutEffect(() => {
    const body = bodyRef.current;
    if (!body) return;
    const saved = keepScroll.current;
    if (saved) {
      keepScroll.current = null;
      // Keep the record the user was reading where it was: the prepended
      // height is exactly the growth of the scroll height.
      body.scrollTop = saved.top + (body.scrollHeight - saved.height);
    } else if (scrollToEnd.current) {
      scrollToEnd.current = false;
      body.scrollTop = body.scrollHeight;
    }
  }, [messages]);

  async function loadOlder() {
    if (!hasMore || loadingOlder) return;
    const body = bodyRef.current;
    keepScroll.current = body
      ? { height: body.scrollHeight, top: body.scrollTop }
      : null;
    const id = request.current;
    setLoadingOlder(true);
    setError("");
    try {
      const page = await api<History>(
        `/sessions/${session.key}/history?before=${cursor}`,
      );
      if (request.current !== id || keyRef.current !== session.key) return;
      setMessages((current) => [...page.messages, ...current]);
      setWarnings((current) => [...new Set([...current, ...page.warnings])]);
      setCursor(page.before);
      setHasMore(page.hasMore);
    } catch (cause) {
      keepScroll.current = null;
      if (request.current !== id) return;
      if (cause instanceof ApiError && cause.status === 409) {
        // The native file changed under the cursor (for example it shrank).
        // Reset to the newest page instead of leaving a broken view.
        setLoadingOlder(false);
        await loadLatest();
        setNotice("历史游标已失效（会话文件已变化），已回到最新一页。");
        return;
      }
      setError("无法加载更早的记录：" + reason(cause));
    } finally {
      if (request.current === id) setLoadingOlder(false);
    }
  }

  return (
    <section
      className="history-view"
      data-testid="history-panel"
      aria-label="对话历史"
    >
      {notice && (
        <p
          className="history-notice"
          role="status"
          data-testid="history-notice"
        >
          {notice}
        </p>
      )}
      {error && (
        <p className="banner error" role="alert">
          {error}
        </p>
      )}
      {warnings.length > 0 && (
        <details className="warnings" open>
          <summary>本页提示（{warnings.length}）</summary>
          {warnings.map((warning, index) => (
            <p key={index}>{warning}</p>
          ))}
        </details>
      )}
      {syncState && (
        <div
          className="sync-boundary"
          data-testid="sync-boundary"
          role="status"
        >
          {syncState.deviceOnline ? "源设备在线" : "源设备已离线"} · 已同步至第{" "}
          {syncState.syncedRecords} 条记录
          {syncState.syncedAt ? ` · ${formatStamp(syncState.syncedAt)}` : ""}
        </div>
      )}

      <div className="history-body" data-testid="history-body" ref={bodyRef}>
        {loading ? (
          <p className="loading">正在读取对话…</p>
        ) : (
          <>
            {hasMore && (
              <button
                className="load-older"
                data-testid="load-older"
                disabled={loadingOlder}
                onClick={() => void loadOlder()}
              >
                {loadingOlder ? "正在加载更早记录…" : "加载更早的记录"}
              </button>
            )}
            {!hasMore && messages.length > 0 && (
              <p className="history-hint">已经到最早一条记录</p>
            )}
            {messages.length === 0 ? (
              <div className="empty">
                <h2>这里还没有可展示的对话</h2>
                <p>
                  新会话可能尚未保存消息，或此格式暂未支持。请在网页终端
                  中查看完整上下文。
                </p>
              </div>
            ) : (
              <ol className="history-messages" data-testid="history-messages">
                {messages.map((message, index) => (
                  <li
                    className={`history-message ${message.role}`}
                    data-testid="history-message"
                    key={`${index}-${message.role}-${message.time ?? ""}`}
                  >
                    <div className="message-meta">
                      <span className={`role ${message.role}`}>
                        {roleNames[message.role] ?? message.role}
                      </span>
                      {message.time && (
                        <time dateTime={message.time}>
                          {formatStamp(message.time)}
                        </time>
                      )}
                    </div>
                    {message.role === "tool" ? (
                      <code
                        className="message-text tool text"
                        data-testid="history-text"
                        title={message.text}
                      >
                        {message.text}
                      </code>
                    ) : (
                      <p className="message-text" data-testid="history-text">
                        {message.text}
                      </p>
                    )}
                  </li>
                ))}
              </ol>
            )}
          </>
        )}
      </div>
    </section>
  );
}
