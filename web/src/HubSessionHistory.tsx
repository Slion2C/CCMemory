import { useEffect, useRef, useState } from "react";
import type { Message } from "./api";
import FoldableText from "./FoldableText";
import { failure } from "./hubFailure";
import {
  buildConversationItems,
  summarizeToolCalls,
} from "./hubConversationModel";
import { emptyHubHistory, loadHubHistory, type HubHistoryWindow } from "./hubHistory";
import { isAbortError } from "./authView";

const roleNames: Record<string, string> = {
  user: "你",
  agent: "助手",
};

// SessionHistory owns the byte-range history view for one Hub lineage.
export default function HubSessionHistory({
  id,
  count,
}: {
  id: string;
  count: number;
}) {
  const [messages, setMessages] = useState<Message[]>([]),
    [error, setError] = useState(""),
    [limit, setLimit] = useState(128);
  const windowRef = useRef<HubHistoryWindow>(emptyHubHistory(id));
  useEffect(() => {
    setMessages([]);
    setLimit(128);
    setError("");
    windowRef.current = emptyHubHistory(id);
  }, [id]);
  // The parent already reloads the session list on a Hub "history" event, so a
  // changed record count is the single incremental trigger here as well.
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
  const items = buildConversationItems(messages);
  return (
    <section className="hub-history" aria-label="规范历史">
      <h3>规范历史</h3>
      <p className="panel-hint">
        Hub 已同步的规范记录；恢复与接力以它为准，不依赖 Runner 在线。
        工具调用和长文本默认折叠，展开可查看原文。
      </p>
      {error && <p role="alert">{error}</p>}
      {limit < count && (
        <button onClick={() => setLimit((n) => n + 128)}>加载更早历史</button>
      )}
      <div className="hub-history-list">
        {items.map((item, index) => {
          if (item.kind === "tools") {
            const summary = summarizeToolCalls(item.calls);
            return (
              <details className="hub-history-tools" key={`tools-${index}`}>
                <summary>
                  工具调用 · {summary.count} 次<span>{summary.names}</span>
                  {summary.errors > 0 && (
                    <em className="failed">{summary.errors} 失败</em>
                  )}
                </summary>
                {item.calls.map((call, i) => (
                  <article
                    className="hub-history-tool"
                    key={call.callId ?? `${index}-${i}`}
                  >
                    <div className="hub-history-row-head">
                      <strong>{call.name}</strong>
                      {call.error && <em className="failed">失败</em>}
                      {call.omitted && <em>长输出已省略</em>}
                    </div>
                    <FoldableText text={call.text} previewLines={4} />
                  </article>
                ))}
              </details>
            );
          }
          if (item.kind === "text") {
            return (
              <article
                className={`hub-history-row role-${item.role}`}
                key={`text-${index}`}
              >
                <div className="hub-history-row-head">
                  <strong>{roleNames[item.role] ?? item.role}</strong>
                </div>
                <FoldableText text={item.text} previewLines={8} />
              </article>
            );
          }
          if (item.kind === "notice") {
            return (
              <p className="hub-history-notice" key={`notice-${index}`}>
                {item.text}
              </p>
            );
          }
          return (
            <article className="hub-history-row" key={`card-${index}`}>
              <div className="hub-history-row-head">
                <strong>{item.meta.kind}</strong>
              </div>
              <FoldableText text={item.text} previewLines={4} />
            </article>
          );
        })}
      </div>
      {!messages.length && <p className="panel-hint">暂无已同步历史。</p>}
    </section>
  );
}
