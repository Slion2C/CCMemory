import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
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
import type { TerminalInputLock } from "./LiveTerminal";

const PAGE = 128;
const MAX_PAGES = 4;
const HISTORY_THRESHOLD = 120;
type Props = {
  lineageId: string;
  agent: Agent;
  run?: { id: string; state: string };
  inputLock?: TerminalInputLock;
  runnerOnline: boolean;
  onSwitchToTerminal: () => void;
};
type SyncState = "loading" | "catching" | "current" | "failed";
type Reader = { refresh: () => Promise<void>; earlier: () => Promise<void> };
type Anchor = { key: string; offset: number };

function toMessages(items: LiveItem[]): Message[] {
  return items.flatMap((item) => {
    if (!item.projection || item.projection.omitted) return [];
    return (item.projection.messages ?? [])
      .filter((m) => m.text || m.meta || (m.kind && m.kind !== "text"))
      .map((m, index) => ({
        viewKey: `${item.seq}:${index}`,
        role: m.role as Message["role"],
        text: m.text ?? "",
        time: m.timestamp,
        meta:
          m.meta ?? (m.kind ? ({ kind: m.kind } as StructuredMeta) : undefined),
      }));
  });
}

// Capture actual visible rows, not total content height. New replies appended
// while history is loading must never count as space prepended above the reader.
function captureAnchor(element: HTMLElement | null): Anchor[] {
  if (!element) return [];
  const viewport = element.getBoundingClientRect();
  return Array.from(
    element.querySelectorAll<HTMLElement>(".conversation-messages > *"),
  )
    .filter(
      (row) =>
        row.getBoundingClientRect().bottom > viewport.top &&
        row.getBoundingClientRect().top < viewport.bottom,
    )
    .slice(0, 4)
    .map((row) => ({
      key: row.getAttribute("data-conversation-key") ?? "",
      offset: row.getBoundingClientRect().top - viewport.top,
    }));
}

/** Latest first on entry, older history on upward scrolling, independent live tail. */
export default function HubChatView({
  lineageId,
  agent,
  run,
  inputLock,
  runnerOnline,
  onSwitchToTerminal,
}: Props) {
  const [items, setItems] = useState<LiveItem[]>([]);
  const messages = useMemo(() => toMessages(items), [items]);
  const [hasEarlier, setHasEarlier] = useState(false);
  const [busyEarlier, setBusyEarlier] = useState(false);
  const [historyError, setHistoryError] = useState("");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [sync, setSync] = useState<SyncState>("loading");
  const [lastRead, setLastRead] = useState<Date | null>(null);
  const [follow, setFollow] = useState(true);
  const [unread, setUnread] = useState(false);
  const [sendNotice, setSendNotice] = useState("");
  const scrollRef = useRef<HTMLDivElement>(null);
  const followRef = useRef(true);
  const initialized = useRef(false);
  const initialPositioned = useRef(false);
  const previousTop = useRef(0);
  const programmatic = useRef(false);
  const anchors = useRef<Anchor[] | null>(null);
  const touchY = useRef<number | null>(null);
  const reader = useRef<Reader | null>(null);
  const submitted = useRef<{ id: string; runId?: string } | null>(null);

  useEffect(() => {
    // Everything mutable about I/O belongs to this effect's lifetime. Old
    // requests/finally blocks cannot unlock or advance the next session.
    const controller = new AbortController();
    let disposed = false;
    let ready = false;
    let liveBusy = false;
    let historyBusy = false;
    let dirty = false;
    let tail = 0;
    let oldest = 0;
    let earlier = false;
    const seen = new Set<number>();
    let continuation: number | undefined;
    let notification: number | undefined;
    const current = () => !disposed && !controller.signal.aborted;

    initialized.current = false;
    initialPositioned.current = false;
    followRef.current = true;
    anchors.current = null;
    previousTop.current = 0;
    submitted.current = null;
    setItems([]);
    setHasEarlier(false);
    setBusyEarlier(false);
    setHistoryError("");
    setLoading(true);
    setError("");
    setSync("loading");
    setLastRead(null);
    setFollow(true);
    setUnread(false);
    setSendNotice("");

    const merge = (incoming: LiveItem[], history = false) => {
      const fresh = incoming.filter((item) => {
        if (seen.has(item.seq)) return false;
        seen.add(item.seq);
        return true;
      });
      if (!fresh.length) return;
      if (history) anchors.current = captureAnchor(scrollRef.current);
      setItems((existing) =>
        [...existing, ...fresh].sort((a, b) => a.seq - b.seq),
      );
      if (!history) {
        const visible = toMessages(fresh);
        if (visible.length && !followRef.current) setUnread(true);
        if (submitted.current && visible.some((m) => m.role === "assistant")) {
          submitted.current = null;
          setSendNotice("");
        }
      }
    };
    const schedule = () => {
      if (!current() || document.hidden || continuation !== undefined) return;
      continuation = window.setTimeout(() => {
        continuation = undefined;
        void refresh();
      }, 0);
    };
    const refresh = async () => {
      if (!current()) return;
      if (liveBusy) {
        dirty = true;
        return;
      }
      liveBusy = true;
      dirty = false;
      let more = false;
      try {
        if (!ready) {
          // A failed first read must retry the latest window, never after=0.
          setLoading(true);
          const page = await conversationItems(
            lineageId,
            0,
            PAGE,
            controller.signal,
          );
          if (!current()) return;
          oldest = page.oldestSeq;
          tail = page.newestSeq;
          earlier = page.hasEarlier;
          ready = true;
          initialized.current = true;
          merge(page.items);
          setHasEarlier(earlier);
          // Always check after this snapshot once: publication during its HTTP
          // request is not necessarily included in the window response.
          dirty = true;
        } else {
          for (let pageNo = 0; pageNo < MAX_PAGES; pageNo++) {
            const page = await liveItems(
              lineageId,
              "projection",
              tail,
              PAGE,
              controller.signal,
            );
            if (!current()) return;
            merge(page.items);
            if (page.items.length && page.next <= tail)
              throw new Error("同步游标未推进，请稍后重试");
            tail = Math.max(tail, page.next);
            more = page.hasMore;
            if (!more) break;
          }
        }
        if (!current()) return;
        setLoading(false);
        setLastRead(new Date());
        setError("");
        setSync(more ? "catching" : "current");
      } catch (cause) {
        if (current()) {
          setLoading(false);
          setSync("failed");
          setError(cause instanceof Error ? cause.message : String(cause));
        }
      } finally {
        liveBusy = false;
        if (current() && (dirty || more)) schedule();
      }
    };
    const loadEarlier = async () => {
      if (
        !current() ||
        !ready ||
        !initialPositioned.current ||
        historyBusy ||
        !earlier ||
        oldest <= 0
      )
        return;
      historyBusy = true;
      followRef.current = false;
      setFollow(false);
      setBusyEarlier(true);
      setHistoryError("");
      try {
        // Metadata-only pages may produce no bubble. Bound automatic extra
        // reads, then wait for another upward gesture rather than walking all.
        for (let i = 0; i < MAX_PAGES; i++) {
          const before = oldest;
          const page = await conversationItems(
            lineageId,
            before,
            PAGE,
            controller.signal,
          );
          if (!current()) return;
          if (
            page.items.length &&
            (page.oldestSeq <= 0 || page.oldestSeq >= before)
          )
            throw new Error("历史游标未推进，请再次上滑重试");
          const hasVisible = toMessages(page.items).length > 0;
          merge(page.items, true);
          if (page.items.length) oldest = page.oldestSeq;
          earlier = page.hasEarlier && page.items.length > 0;
          setHasEarlier(earlier);
          if (hasVisible || !earlier) break;
        }
      } catch (cause) {
        if (current())
          setHistoryError(
            cause instanceof Error
              ? cause.message
              : "历史读取失败，请再次上滑重试",
          );
      } finally {
        if (current()) {
          historyBusy = false;
          setBusyEarlier(false);
        }
      }
    };
    const activeReader: Reader = { refresh, earlier: loadEarlier };
    reader.current = activeReader;
    const changed = (event: Event) => {
      const resource = (event as CustomEvent<string>).detail;
      if (resource !== "live" && resource !== "all") return;
      // Remember notifications arriving during a request, without a second
      // concurrent tail read. Hidden pages catch up when made visible.
      if (liveBusy) dirty = true;
      window.clearTimeout(notification);
      notification = window.setTimeout(() => {
        if (!document.hidden) void refresh();
      }, 150);
    };
    const resume = () => {
      if (!document.hidden) void refresh();
    };
    const poll = window.setInterval(resume, 2000);
    window.addEventListener("agentrepo-change", changed);
    window.addEventListener("focus", resume);
    document.addEventListener("visibilitychange", resume);
    void refresh();
    return () => {
      disposed = true;
      controller.abort();
      window.clearInterval(poll);
      window.clearTimeout(continuation);
      window.clearTimeout(notification);
      window.removeEventListener("agentrepo-change", changed);
      window.removeEventListener("focus", resume);
      document.removeEventListener("visibilitychange", resume);
      if (reader.current === activeReader) reader.current = null;
    };
  }, [lineageId]);

  // Layout-time restoration anchors to a visible row. Appending a reply cannot
  // inflate the prepended height and move the reader into a different message.
  useLayoutEffect(() => {
    const element = scrollRef.current;
    if (!element || loading || !initialized.current) return;
    programmatic.current = true;
    if (!initialPositioned.current) {
      element.scrollTop = element.scrollHeight;
      initialPositioned.current = true;
    } else if (anchors.current) {
      const top = element.getBoundingClientRect().top;
      const rows = Array.from(
        element.querySelectorAll<HTMLElement>(".conversation-messages > *"),
      );
      for (const anchor of anchors.current) {
        const match = rows.find(
          (row) =>
            anchor.key &&
            row.getAttribute("data-conversation-key") === anchor.key,
        );
        if (match) {
          element.scrollTop +=
            match.getBoundingClientRect().top - top - anchor.offset;
          break;
        }
      }
      anchors.current = null;
    } else if (followRef.current) {
      element.scrollTop = element.scrollHeight;
    }
    previousTop.current = element.scrollTop;
    const frame = requestAnimationFrame(() => {
      programmatic.current = false;
    });
    return () => {
      cancelAnimationFrame(frame);
      programmatic.current = false;
    };
  }, [items, loading]);

  useEffect(() => {
    submitted.current = null;
    setSendNotice("");
  }, [run?.id]);

  const jumpToLatest = async () => {
    const activeReader = reader.current;
    followRef.current = true;
    setFollow(true);
    setUnread(false);
    await activeReader?.refresh();
    if (reader.current === activeReader && scrollRef.current)
      scrollRef.current.scrollTop = scrollRef.current.scrollHeight;
  };
  const upwardGesture = () => {
    if (
      !programmatic.current &&
      initialPositioned.current &&
      (scrollRef.current?.scrollTop ?? Infinity) < HISTORY_THRESHOLD
    ) {
      void reader.current?.earlier();
    }
  };
  const onScroll = () => {
    const element = scrollRef.current;
    if (!element) return;
    const up = element.scrollTop < previousTop.current;
    previousTop.current = element.scrollTop;
    if (programmatic.current || !initialPositioned.current) return;
    const atBottom =
      element.scrollHeight - element.scrollTop - element.clientHeight < 80;
    followRef.current = atBottom;
    setFollow(atBottom);
    if (atBottom) setUnread(false);
    if (up && element.scrollTop < HISTORY_THRESHOLD)
      void reader.current?.earlier();
  };
  const syncLabel =
    sync === "failed"
      ? "同步中断，正在重试…"
      : sync === "loading"
        ? "正在读取最新消息…"
        : sync === "catching"
          ? "正在同步更多消息…"
          : lastRead
            ? `已读取最新投影 · ${lastRead.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" })}`
            : "已读取最新投影";

  return (
    <div className="chat-view hub-chat" data-testid="hub-chat-view">
      <div
        className="chat-scroll"
        ref={scrollRef}
        onScroll={onScroll}
        data-testid="hub-chat-scroll"
        onWheel={(event) => {
          if (event.deltaY < 0) upwardGesture();
        }}
        onTouchStart={(event) => {
          touchY.current = event.touches[0]?.clientY ?? null;
        }}
        onTouchMove={(event) => {
          const y = event.touches[0]?.clientY;
          if (
            y !== undefined &&
            touchY.current !== null &&
            y > touchY.current + 4
          )
            upwardGesture();
          touchY.current = y ?? null;
        }}
      >
        {!loading && (
          <p
            className="chat-hint"
            role="status"
            data-testid="hub-chat-history-status"
          >
            {busyEarlier
              ? "正在加载历史…"
              : historyError
                ? `${historyError} · 再次上滑重试`
                : hasEarlier
                  ? "向上滚动查看更早消息"
                  : "已到会话开始"}
          </p>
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
          <ConversationMessages
            messages={messages}
            agentName={agentName(agent)}
            messageTestId="hub-chat-message"
          />
        )}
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
        <p
          className="chat-send-notice"
          role="status"
          data-testid="hub-chat-send-status"
        >
          {sendNotice}
        </p>
      )}
      <ChatComposer
        key={`${lineageId}:${run?.id ?? "none"}`}
        launch={
          run
            ? {
                id: run.id,
                status:
                  runnerOnline &&
                  ["running", "initializing"].includes(run.state)
                    ? "running"
                    : "exited",
              }
            : undefined
        }
        readonlyReason={
          !runnerOnline
            ? "Runner 当前离线，暂时不能发送。"
            : "请先在所选 Runner 启动会话，运行后即可发送。"
        }
        inputLock={inputLock}
        onSwitchToTerminal={onSwitchToTerminal}
        showInterrupt
        showTerminalSwitch
        statusLabel="发送到当前 Runner 终端"
        sendInput={async (input) => {
          const activeReader = reader.current;
          const result = await api<{ ok: boolean }>(
            `/hub/executions/${encodeURIComponent(lineageId)}/chat-input`,
            "POST",
            { ...input, runId: run?.id },
          );
          if (reader.current === activeReader && input.kind === "prompt") {
            submitted.current = { id: input.id, runId: run?.id };
            setSendNotice(
              "已发送，等待 Runner 同步回复。首次确认或审批请到终端处理。",
            );
            void activeReader?.refresh();
          }
          return result;
        }}
      />
    </div>
  );
}
