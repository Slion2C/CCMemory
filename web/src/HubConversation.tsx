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
import { loadHubHistory } from "./hubHistory";
import { useLiveRefresh } from "./liveRefresh";
import HubComposer from "./HubComposer";
import type { TerminalInputApi, TerminalInputState } from "./LiveTerminal";
import ToolCard from "./ToolCard";

type Turn =
  | { kind: "notice"; text: string }
  | {
      kind: "turn";
      role: "user" | "agent";
      items: Exclude<ConversationItem, { kind: "notice" }>[];
    };

function toTurns(items: ConversationItem[]): Turn[] {
  const turns: Turn[] = [];
  for (const item of items) {
    if (item.kind === "notice") {
      turns.push({ kind: "notice", text: item.text });
      continue;
    }
    if (item.kind === "text" && item.role === "user") {
      turns.push({ kind: "turn", role: "user", items: [item] });
      continue;
    }
    const last = turns.at(-1);
    if (last?.kind === "turn" && last.role === "agent") {
      last.items.push(item);
    } else {
      turns.push({ kind: "turn", role: "agent", items: [item] });
    }
  }
  return turns;
}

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
}: {
  id: string;
  count: number;
  running: boolean;
  runId?: string;
  agentLabel: string;
  inputState?: TerminalInputState;
  inputApi?: TerminalInputApi | null;
  onOpenTerminal: () => void;
}) {
  const [messages, setMessages] = useState<Message[]>([]),
    [error, setError] = useState(""),
    [limit, setLimit] = useState(128);
  const scrollRef = useRef<HTMLDivElement>(null);
  const scrolled = useRef(false);

  useEffect(() => {
    setMessages([]);
    setLimit(128);
    setError("");
    scrolled.current = false;
  }, [id]);

  const load = useCallback(
    async (current: () => boolean) => {
      try {
        const out = await loadHubHistory(id, count, limit);
        if (current()) {
          setMessages(out);
          setError("");
        }
      } catch (cause) {
        if (current()) setError(failure(cause));
      }
    },
    [id, count, limit],
  );
  useLiveRefresh(load, "history");

  useEffect(() => {
    if (scrolled.current || !messages.length) return;
    const element = scrollRef.current;
    if (element) element.scrollTop = element.scrollHeight;
    scrolled.current = true;
  }, [messages.length]);

  const turns = toTurns(buildConversationItems(messages, running));
  return (
    <section className="hub-conversation" aria-label="对话">
      <div className="hub-conversation-note">
        <span>来自 Hub 规范历史；恢复与接力以它为准。</span>
        {running && (
          <button type="button" onClick={onOpenTerminal}>
            <Terminal size={14} aria-hidden />
            正在运行 · 打开终端
          </button>
        )}
      </div>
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
      <div className="hub-conversation-scroll" ref={scrollRef}>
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
        {!turns.length && !error && (
          <div className="hub-conversation-empty">
            <p>暂无已同步对话。</p>
            <p className="panel-hint">
              运行中可切到终端看实时输出；Runner 上传预览后可在实时投影查看。
            </p>
          </div>
        )}
      </div>
      {running && inputState && (
        <HubComposer
          state={inputState}
          api={inputApi ?? null}
          sessionId={id}
          runId={runId}
          onOpenTerminal={onOpenTerminal}
        />
      )}
    </section>
  );
}
