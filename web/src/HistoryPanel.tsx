import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { X } from "lucide-react";
import { ApiError, api, type History, type Message, type Session } from "./api";

const agentNames: Record<string, string> = {
  codex: "Codex",
  claude: "Claude Code",
};

const roleNames: Record<Message["role"], string> = {
  user: "你",
  assistant: "助手",
  tool: "工具",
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
  onClose: () => void;
};

/** Read-only conversation view. It loads the newest page first and walks
 * backwards by byte cursor; old pages are prepended without moving the
 * content the user is currently reading. */
export default function HistoryPanel({ session, onClose }: Props) {
  const [messages, setMessages] = useState<Message[]>([]);
  const [warnings, setWarnings] = useState<string[]>([]);
  const [cursor, setCursor] = useState(0);
  const [hasMore, setHasMore] = useState(false);
  const [loading, setLoading] = useState(true);
  const [loadingOlder, setLoadingOlder] = useState(false);
  const [notice, setNotice] = useState("");
  const [error, setError] = useState("");

  const bodyRef = useRef<HTMLDivElement>(null);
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
    scrollToEnd.current = true;
    try {
      const page = await api<History>(`/sessions/${session.key}/history`);
      if (request.current !== id) return;
      setMessages(page.messages);
      setWarnings(page.warnings);
      setCursor(page.before);
      setHasMore(page.hasMore);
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

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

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
    <>
      <button
        className="history-backdrop"
        aria-label="关闭对话历史"
        onClick={onClose}
      />
      <aside
        className="history-panel"
        data-testid="history-panel"
        role="dialog"
        aria-modal="true"
        aria-label="对话历史"
      >
        <header className="history-head">
          <div className="history-identity">
            <span className={`agent-badge ${session.agent}`}>
              {agentNames[session.agent] ?? session.agent}
            </span>
            <h2>{session.title}</h2>
            <p>
              <code>{session.cwd || "—"}</code> · <code>{session.id}</code>
            </p>
          </div>
          <button className="history-close" onClick={onClose} aria-label="关闭对话历史">
            <X size={16} aria-hidden />
            关闭
          </button>
        </header>

        {notice && (
          <p className="history-notice" role="status" data-testid="history-notice">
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
                    新会话可能尚未保存消息，或此格式暂未支持。请在原生 Agent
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
                          <time dateTime={message.time}>{formatStamp(message.time)}</time>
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
      </aside>
    </>
  );
}
