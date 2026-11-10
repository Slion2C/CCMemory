import { useCallback, useEffect, useRef, useState } from "react";
import { ArrowDown } from "lucide-react";
import { api, liveItems, agentName, type Agent, type LivePage, type LiveProjectionRecord, type Message, type StructuredMeta } from "./api";
import ChatComposer from "./ChatComposer";
import ConversationMessages from "./ConversationMessages";

const PAGE = 50;
type Props = {
  lineageId: string;
  agent: Agent;
  run?: { id: string; state: string };
  runnerOnline: boolean;
  onSwitchToTerminal: () => void;
};

/** The projection is a reading source; sends use the current run's PTY relay. */
export default function HubChatView({ lineageId, agent, run, runnerOnline, onSwitchToTerminal }: Props) {
  const [messages, setMessages] = useState<Message[]>([]);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [hasMore, setHasMore] = useState(false);
  const [follow, setFollow] = useState(true);
  const [unread, setUnread] = useState(false);
  const [sendNotice, setSendNotice] = useState("");
  const scrollRef = useRef<HTMLDivElement>(null);
  const endRef = useRef<HTMLDivElement>(null);
  const followRef = useRef(true);
  const cursor = useRef(0);
  const busyRef = useRef(false);
  const hasMoreRef = useRef(false);
  const token = useRef(0);
  const seen = useRef(new Set<number>());
  const preservingPage = useRef(false);

  const apply = useCallback((page: LivePage) => {
    const batch: Message[] = [];
    for (const item of page.items) {
      if (seen.current.has(item.seq)) continue;
      seen.current.add(item.seq);
      const record: LiveProjectionRecord | undefined = item.projection;
      if (!record || record.omitted) continue;
      for (const message of record.messages ?? []) {
        if (!message.text && !message.meta && (!message.kind || message.kind === "text")) continue;
        batch.push({
          // Keep unknown runtime roles; the shared renderer gives them a neutral label.
          role: message.role as Message["role"],
          text: message.text ?? "",
          time: message.timestamp,
          meta: message.meta ?? (message.kind ? { kind: message.kind } as StructuredMeta : undefined),
        });
      }
    }
    if (batch.length) {
      setMessages((current) => current.concat(batch));
      if (!followRef.current) setUnread(true);
      if (batch.some((message) => message.role === "assistant")) setSendNotice("");
    }
    cursor.current = Math.max(cursor.current, page.next);
    hasMoreRef.current = page.hasMore;
    setHasMore(page.hasMore);
  }, []);

  const fetchPage = useCallback(async (after: number, id: number): Promise<LivePage | null> => {
    try {
      const page = await liveItems(lineageId, "projection", after, PAGE);
      return token.current === id ? page : null;
    } catch (cause) {
      if (token.current === id) setError(cause instanceof Error ? cause.message : String(cause));
      return null;
    }
  }, [lineageId]);

  useEffect(() => {
    const id = ++token.current;
    cursor.current = 0;
    seen.current = new Set();
    hasMoreRef.current = false;
    busyRef.current = true;
    followRef.current = true;
    preservingPage.current = false;
    setMessages([]);
    setHasMore(false);
    setBusy(false);
    setFollow(true);
    setUnread(false);
    setSendNotice("");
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
      // Historical pagination stays explicit; polling only starts at the tail.
      if (busyRef.current || hasMoreRef.current || token.current !== id) return;
      busyRef.current = true;
      const page = await fetchPage(cursor.current, id);
      if (token.current !== id) return;
      if (page) { apply(page); setError(""); }
      busyRef.current = false;
    }, 2000);
    return () => { window.clearInterval(interval); token.current++; };
  }, [fetchPage, apply]);

  useEffect(() => {
    if (preservingPage.current) {
      preservingPage.current = false;
      return;
    }
    if (follow) endRef.current?.scrollIntoView({ block: "end" });
  }, [messages, follow]);

  useEffect(() => { setSendNotice(""); }, [run?.id]);

  const loadMore = async () => {
    if (busyRef.current || !hasMoreRef.current) return;
    busyRef.current = true;
    setBusy(true);
    const id = token.current;
    const page = await fetchPage(cursor.current, id);
    if (token.current !== id) return;
    if (page) { preservingPage.current = true; apply(page); }
    busyRef.current = false;
    setBusy(false);
  };
  const onScroll = () => {
    const element = scrollRef.current;
    if (!element) return;
    const atBottom = element.scrollHeight - element.scrollTop - element.clientHeight < 80;
    followRef.current = atBottom;
    setFollow(atBottom);
    if (atBottom) setUnread(false);
  };

  return (
    <div className="chat-view hub-chat" data-testid="hub-chat-view">
      <div className="chat-scroll" ref={scrollRef} onScroll={onScroll} data-testid="hub-chat-scroll">
        <p className="chat-hint">回复随 Runner 同步更新 · 脱敏投影</p>
        {error && <p className="chat-notice error">{error}</p>}
        {loading ? <p className="chat-empty">正在读取投影…</p> : messages.length === 0 ? (
          <p className="chat-empty" data-testid="hub-chat-empty">还没有可显示的投影内容。Runner 上传投影后这里会自动出现对话。</p>
        ) : <ConversationMessages messages={messages} agentName={agentName(agent)} messageTestId="hub-chat-message" />}
        {hasMore && <button type="button" className="chat-more" onClick={loadMore} disabled={busy}>{busy ? "正在加载…" : "加载更多投影"}</button>}
        <div ref={endRef} />
      </div>
      {!follow && <button type="button" className="chat-jump" data-testid="hub-chat-jump" onClick={() => {
        followRef.current = true; setFollow(true); setUnread(false); endRef.current?.scrollIntoView({ block: "end" });
      }}><ArrowDown size={14} aria-hidden />{unread ? "有新消息 · 回到最新" : "回到最新"}</button>}
      {sendNotice && <p className="chat-send-notice" role="status" data-testid="hub-chat-send-status">{sendNotice}</p>}
      <ChatComposer
        key={`${lineageId}:${run?.id ?? "none"}`}
        launch={run ? { id: run.id, status: runnerOnline && ["running", "initializing"].includes(run.state) ? "running" : "exited" } : undefined}
        readonlyReason={!runnerOnline ? "Runner 当前离线，暂时不能发送。" : "请先在所选 Runner 启动会话，运行后即可发送。"}
        onSwitchToTerminal={onSwitchToTerminal}
        showInterrupt
        showTerminalSwitch
        statusLabel="发送到当前 Runner 终端"
        sendInput={async (input) => {
          const result = await api<{ ok: boolean }>(`/hub/executions/${encodeURIComponent(lineageId)}/chat-input`, "POST", { ...input, runId: run?.id });
          if (input.kind === "prompt") setSendNotice("已发送，等待 Runner 同步回复。首次确认或审批请到终端处理。");
          return result;
        }}
      />
    </div>
  );
}
