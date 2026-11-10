import { useCallback, useEffect, useRef, useState } from "react";
import { ArrowDown } from "lucide-react";
import {
  api,
  agentName,
  conversationItems,
  liveItems,
  type Agent,
  type LiveItem,
  type Message,
  type StructuredMeta,
} from "./api";
import ChatComposer from "./ChatComposer";
import ConversationMessages from "./ConversationMessages";

const PAGE = 128;
// One catch-up pass reads at most this many pages before yielding, so a long
// backlog cannot block the page; the remaining tail continues on the next pass.
const CATCH_UP_PAGES = 4;

type SyncState = "loading" | "catching" | "current" | "failed";

type Props = {
  lineageId: string;
  agent: Agent;
  run?: { id: string; state: string };
  runnerOnline: boolean;
  onSwitchToTerminal: () => void;
};

function toMessages(items: LiveItem[]): Message[] {
  const out: Message[] = [];
  for (const item of items) {
    const record = item.projection;
    if (!record || record.omitted) continue;
    for (const message of record.messages ?? []) {
      if (!message.text && !message.meta && (!message.kind || message.kind === "text")) continue;
      out.push({
        // Keep unknown runtime roles; the shared renderer gives them a neutral label.
        role: message.role as Message["role"],
        text: message.text ?? "",
        time: message.timestamp,
        meta: message.meta ?? (message.kind ? ({ kind: message.kind } as StructuredMeta) : undefined),
      });
    }
  }
  return out;
}

/**
 * HubChatView reads a remote session the way the local chat view reads a native
 * transcript. History and live updates use separate cursors: the first load
 * opens on the newest projection window, "加载更早消息" walks strictly older
 * records, and the incremental cursor keeps polling the tail regardless of how
 * much history is still unloaded.
 *
 * Input is forwarded to the current run's worker through the Hub relay; the
 * projection stays a read-only, history-only source.
 */
export default function HubChatView({ lineageId, agent, run, runnerOnline, onSwitchToTerminal }: Props) {
  const [messages, setMessages] = useState<Message[]>([]);
  const [hasEarlier, setHasEarlier] = useState(false);
  const [busyEarlier, setBusyEarlier] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [sync, setSync] = useState<SyncState>("loading");
  const [lastRead, setLastRead] = useState<Date | null>(null);
  const [follow, setFollow] = useState(true);
  const [unread, setUnread] = useState(false);
  const [sendNotice, setSendNotice] = useState("");

  const scrollRef = useRef<HTMLDivElement>(null);
  const endRef = useRef<HTMLDivElement>(null);
  const followRef = useRef(true);
  const tailCursor = useRef(0);
  const oldestSeq = useRef(0);
  const seen = useRef(new Set<number>());
  const token = useRef(0);
  const liveBusy = useRef(false);
  const earlierBusy = useRef(false);
  const pendingScroll = useRef<number | null>(null);
  const initialScroll = useRef(true);
  const catchUpQueued = useRef(false);
  const notifyTimer = useRef<number | undefined>(undefined);

  const appendChunk = useCallback((items: LiveItem[]) => {
    const fresh = items.filter((item) => {
      if (seen.current.has(item.seq)) return false;
      seen.current.add(item.seq);
      return true;
    });
    if (!fresh.length) return 0;
    const batch = toMessages(fresh);
    if (batch.length) {
      setMessages((current) => current.concat(batch));
      if (!followRef.current) setUnread(true);
      if (batch.some((message) => message.role === "assistant")) setSendNotice("");
    }
    return fresh.length;
  }, []);

  /** catchUp reads forward from the tail cursor until a pass finds nothing new. */
  const catchUp = useCallback(
    async (id: number) => {
      if (liveBusy.current || token.current !== id) return;
      liveBusy.current = true;
      let added = 0;
      let more = false;
      try {
        for (let page = 0; page < CATCH_UP_PAGES; page++) {
          const result = await liveItems(lineageId, "projection", tailCursor.current, PAGE);
          if (token.current !== id) return;
          if (!result.items.length) {
            more = false;
            break;
          }
          added += appendChunk(result.items);
          tailCursor.current = Math.max(tailCursor.current, result.next);
          setLastRead(new Date());
          more = result.hasMore;
          if (!more) break;
        }
      } catch (cause) {
        if (token.current === id) {
          setSync("failed");
          setError(cause instanceof Error ? cause.message : String(cause));
        }
        return;
      } finally {
        liveBusy.current = false;
      }
      if (token.current !== id) return;
      setError("");
      if (more) {
        // A large backlog continues after the current paint, not inside it.
        setSync("catching");
        if (!catchUpQueued.current) {
          catchUpQueued.current = true;
          window.setTimeout(() => {
            catchUpQueued.current = false;
            void catchUp(id);
          }, 0);
        }
        return;
      }
      setSync("current");
    },
    [appendChunk, lineageId],
  );

  // The newest window is fetched once per session. Everything else is either an
  // explicit older page or an incremental tail read.
  useEffect(() => {
    const id = ++token.current;
    tailCursor.current = 0;
    oldestSeq.current = 0;
    seen.current = new Set();
    liveBusy.current = false;
    earlierBusy.current = false;
    pendingScroll.current = null;
    initialScroll.current = true;
    followRef.current = true;
    catchUpQueued.current = false;
    setMessages([]);
    setHasEarlier(false);
    setBusyEarlier(false);
    setFollow(true);
    setUnread(false);
    setSendNotice("");
    setError("");
    setLoading(true);
    setSync("loading");
    setLastRead(null);
    void (async () => {
      try {
        const page = await conversationItems(lineageId, 0, PAGE);
        if (token.current !== id) return;
        for (const item of page.items) seen.current.add(item.seq);
        setMessages(toMessages(page.items));
        oldestSeq.current = page.oldestSeq;
        tailCursor.current = page.newestSeq;
        setHasEarlier(page.hasEarlier);
        setLastRead(new Date());
        setSync("current");
      } catch (cause) {
        if (token.current !== id) return;
        setSync("failed");
        setError(cause instanceof Error ? cause.message : String(cause));
      } finally {
        if (token.current === id) setLoading(false);
      }
    })();
    return () => {
      token.current++;
    };
  }, [lineageId]);

  useEffect(() => {
    if (loading) return;
    const id = token.current;
    const interval = window.setInterval(() => {
      if (document.hidden) return;
      void catchUp(id);
    }, 2000);
    const changed = (event: Event) => {
      const resource = (event as CustomEvent<string>).detail;
      if (resource !== "live" && resource !== "all") return;
      // Same 150ms coalescing the directory views use: one Hub publish burst
      // causes one catch-up, not one request per item.
      window.clearTimeout(notifyTimer.current);
      notifyTimer.current = window.setTimeout(() => {
        if (!document.hidden) void catchUp(id);
      }, 150);
    };
    window.addEventListener("agentrepo-change", changed);
    // Coming back to the tab or the window must not wait for the next poll: the
    // page may have been hidden through several replies.
    const resume = () => {
      if (!document.hidden) void catchUp(id);
    };
    window.addEventListener("focus", resume);
    document.addEventListener("visibilitychange", resume);
    return () => {
      window.clearInterval(interval);
      window.clearTimeout(notifyTimer.current);
      window.removeEventListener("agentrepo-change", changed);
      window.removeEventListener("focus", resume);
      document.removeEventListener("visibilitychange", resume);
    };
  }, [catchUp, loading]);

  useEffect(() => {
    const element = scrollRef.current;
    if (!element) return;
    if (pendingScroll.current !== null) {
      // Prepending history keeps the reader on the same message.
      element.scrollTop += element.scrollHeight - pendingScroll.current;
      pendingScroll.current = null;
      return;
    }
    if (initialScroll.current) {
      initialScroll.current = false;
      endRef.current?.scrollIntoView({ block: "end" });
      return;
    }
    if (follow) endRef.current?.scrollIntoView({ block: "end" });
  }, [messages, follow]);

  useEffect(() => {
    setSendNotice("");
  }, [run?.id]);

  const loadEarlier = async () => {
    if (earlierBusy.current || !hasEarlier) return;
    earlierBusy.current = true;
    setBusyEarlier(true);
    const id = token.current;
    const element = scrollRef.current;
    try {
      const page = await conversationItems(lineageId, oldestSeq.current, PAGE);
      if (token.current !== id) return;
      const fresh = page.items.filter((item) => !seen.current.has(item.seq));
      for (const item of fresh) seen.current.add(item.seq);
      if (fresh.length) {
        if (element) pendingScroll.current = element.scrollHeight;
        setMessages((current) => toMessages(fresh).concat(current));
      }
      if (fresh.length) oldestSeq.current = page.oldestSeq;
      setHasEarlier(page.hasEarlier);
      setError("");
    } catch (cause) {
      if (token.current === id) {
        setError(cause instanceof Error ? cause.message : String(cause));
      }
    } finally {
      if (token.current === id) {
        earlierBusy.current = false;
        setBusyEarlier(false);
      }
    }
  };

  const jumpToLatest = async () => {
    followRef.current = true;
    setFollow(true);
    setUnread(false);
    await catchUp(token.current);
    endRef.current?.scrollIntoView({ block: "end" });
  };

  const onScroll = () => {
    const element = scrollRef.current;
    if (!element) return;
    const atBottom = element.scrollHeight - element.scrollTop - element.clientHeight < 80;
    followRef.current = atBottom;
    setFollow(atBottom);
    if (atBottom) setUnread(false);
  };

  const syncLabel =
    sync === "failed"
      ? "同步中断，正在重试…"
      : sync === "loading"
        ? "正在读取最新消息…"
        : sync === "catching"
          ? "正在同步更多消息…"
          : lastRead
            ? `已追到最新 · ${lastRead.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" })}`
            : "已追到最新";

  return (
    <div className="chat-view hub-chat" data-testid="hub-chat-view">
      <div className="chat-scroll" ref={scrollRef} onScroll={onScroll} data-testid="hub-chat-scroll">
        {hasEarlier && (
          <button
            type="button"
            className="chat-more"
            onClick={() => void loadEarlier()}
            disabled={busyEarlier}
            data-testid="hub-chat-earlier"
          >
            {busyEarlier ? "正在加载…" : "加载更早消息"}
          </button>
        )}
        <p className="chat-hint" data-testid="hub-chat-sync">
          {syncLabel} · 回复来自脱敏投影
        </p>
        {error && <p className="chat-notice error">{error}</p>}
        {loading ? (
          <p className="chat-empty">正在读取最新消息…</p>
        ) : messages.length === 0 ? (
          <p className="chat-empty" data-testid="hub-chat-empty">
            还没有可显示的投影内容。Runner 上传投影后这里会自动出现对话。
          </p>
        ) : (
          <ConversationMessages messages={messages} agentName={agentName(agent)} messageTestId="hub-chat-message" />
        )}
        <div ref={endRef} />
      </div>
      {!follow && (
        <button
          type="button"
          className="chat-jump"
          data-testid="hub-chat-jump"
          onClick={() => void jumpToLatest()}
        >
          <ArrowDown size={14} aria-hidden />
          {unread ? "有新消息 · 回到最新" : "回到最新"}
        </button>
      )}
      {sendNotice && (
        <p className="chat-send-notice" role="status" data-testid="hub-chat-send-status">
          {sendNotice}
        </p>
      )}
      <ChatComposer
        key={`${lineageId}:${run?.id ?? "none"}`}
        launch={run ? { id: run.id, status: runnerOnline && ["running", "initializing"].includes(run.state) ? "running" : "exited" } : undefined}
        readonlyReason={!runnerOnline ? "Runner 当前离线，暂时不能发送。" : "请先在所选 Runner 启动会话，运行后即可发送。"}
        onSwitchToTerminal={onSwitchToTerminal}
        showInterrupt
        showTerminalSwitch
        statusLabel="发送到当前 Runner 终端"
        sendInput={async (input) => {
          const result = await api<{ ok: boolean }>(
            `/hub/executions/${encodeURIComponent(lineageId)}/chat-input`,
            "POST",
            { ...input, runId: run?.id },
          );
          if (input.kind === "prompt") {
            setSendNotice("已发送，等待 Runner 同步回复。首次确认或审批请到终端处理。");
            // An accepted prompt usually produces a record within a second or
            // two; catching up once shortens the perceived wait.
            void catchUp(token.current);
          }
          return result;
        }}
      />
    </div>
  );
}
