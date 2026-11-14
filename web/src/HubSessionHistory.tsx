import { useCallback, useState } from "react";
import { api, type Message } from "./api";
import { failure } from "./hubFailure";
import { useLiveRefresh } from "./liveRefresh";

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
  const load = useCallback(
    async (current: () => boolean) => {
      try {
        const start = Math.max(0, count - limit);
        const out: Message[] = [];
        for (let after = start; after < count; ) {
          const page = await api<{ lines: string[] }>(
            `/hub/protocol/lineages/${encodeURIComponent(id)}/history?after=${after}`,
          );
          if (!current()) return;
          if (!page.lines.length) break;
          for (const line of page.lines) {
            const row = JSON.parse(line) as { messages: Message[] };
            out.push(...row.messages);
          }
          after += page.lines.length;
        }
        if (current()) {
          setMessages(out);
          setError("");
        }
      } catch (e) {
        if (current()) setError(failure(e));
      }
    },
    [id, count, limit],
  );
  useLiveRefresh(load, "history");
  return (
    <section className="hub-history" aria-label="会话历史">
      {error && <p role="alert">{error}</p>}
      {limit < count && (
        <button onClick={() => setLimit((n) => n + 128)}>加载更早历史</button>
      )}
      {messages.map((m, i) => (
        <article key={i}>
          <strong>{m.role}</strong>
          <pre>{m.text}</pre>
        </article>
      ))}
      {!messages.length && <p className="panel-hint">暂无已同步历史。</p>}
    </section>
  );
}
