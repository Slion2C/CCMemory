import { useCallback, useEffect, useRef, useState } from "react";
import { RefreshCw } from "lucide-react";
import { Terminal } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { chunkTerminalInput, CTRL_C } from "./input";
import { checkStreamAuthentication } from "./api";
import { sessionCurrent, sessionEpoch, sessionSignal } from "./authView";
import { viewportMismatch as measuredViewportMismatch } from "./terminalSizing";
import {
  FRAME_MODE,
  FRAME_SIZE,
  MAX_COLS,
  MAX_ROWS,
  MIN_COLS,
  MIN_ROWS,
  modeRequest,
  parseControlFrame,
  sizeRequest,
  type ControlFrame,
} from "./protocol";

export type Connection = "connecting" | "connected" | "closed" | "failed";

export type TerminalInputState = {
  connection: Connection;
  writable: boolean;
  writer: boolean;
  reason: string;
  modePending: boolean;
};

export type TerminalInputApi = {
  /** Acquire the worker's writer lease and wait for its authoritative mode frame. */
  acquire: () => Promise<boolean>;
  /**
   * Acquire the writer lease, asking the operator before preempting another
   * window. `auto` suppresses repeated prompts on automatic reconnect attempts;
   * `user` always prompts (the top-bar "抢占输入" affordance).
   */
  requestControl: (source?: "auto" | "user") => Promise<boolean>;
  release: () => void;
  /** Write text into the shared PTY; acquires the lease first when needed. */
  send: (text: string) => Promise<{ ok: boolean; error?: string }>;
  retry: () => void;
};

const connectionLabels: Record<Connection, string> = {
  connecting: "正在连接实时终端…",
  connected: "已连接",
  closed: "连接已断开，可重新连接",
  failed: "连接失败：终端可能尚未就绪或已退出",
};

type Size = { cols: number; rows: number };

// The worker owns the shared PTY size; the browser only mirrors it. The default
// here is the same 100x30 the worker starts from, and FRAME_SIZE is the sole
// authority after that.
const DEFAULT_SIZE: Size = { cols: 100, rows: 30 };

// xterm 6 reserves this many CSS pixels for its overlay scrollbar; fitting the
// shared PTY to the visible panel must not hide the last columns behind it.
const SCROLLBAR_RESERVE = 14;

function clamp(value: number, min: number, max: number): number {
  return Math.min(max, Math.max(min, value));
}

/** measureFitSize fits the shared PTY to the scroll viewport, not to the xterm
 * host. The host keeps its intrinsic (authoritative cols x rows) width so a wide
 * PTY stays scrollable; measuring it would always propose the current size. */
function measureFitSize(
  scrollEl: HTMLElement,
  term: Terminal,
): Size | null {
  const screen = term.element?.querySelector<HTMLElement>(".xterm-screen");
  if (!screen || term.cols <= 0 || term.rows <= 0) return null;
  const rect = screen.getBoundingClientRect();
  const cellWidth = rect.width / term.cols;
  const cellHeight = rect.height / term.rows;
  if (!(cellWidth > 0) || !(cellHeight > 0)) return null;
  const style = window.getComputedStyle(scrollEl);
  const padX =
    (parseFloat(style.paddingLeft) || 0) + (parseFloat(style.paddingRight) || 0);
  const padY =
    (parseFloat(style.paddingTop) || 0) + (parseFloat(style.paddingBottom) || 0);
  const scrollbarReserve =
    term.options.scrollback === 0 ? 0 : SCROLLBAR_RESERVE;
  const width = scrollEl.clientWidth - padX - scrollbarReserve;
  const height = scrollEl.clientHeight - padY;
  if (width <= 0 || height <= 0) return null;
  return {
    cols: clamp(Math.floor(width / cellWidth), MIN_COLS, MAX_COLS),
    rows: clamp(Math.floor(height / cellHeight), MIN_ROWS, MAX_ROWS),
  };
}

// LiveTerminal is the browser view of the worker-owned PTY. Keyboard and paste
// bytes are forwarded unchanged (chunked under the WebSocket limit), input is
// only accepted after the worker's explicit mode frame and only by the single
// browser holding the writer lease.
//
// compact is the Hub session terminal: its controls live in the session status
// row instead of a terminal toolbar. It acquires input on connect (prompting
// before preempting another window), follows viewport changes automatically,
// and reconnects on its own. The local terminal keeps the explicit toolbar.
export default function LiveTerminal({
  launchId,
  remotePath,
  hidden = false,
  compact = false,
  onInputApi,
  onInputState,
}: {
  launchId: string;
  remotePath?: string;
  /** Keep the connection and xterm mounted while another tab is visible. */
  hidden?: boolean;
  /** Hub session mode: no toolbar, automatic input/resize/reconnect. */
  compact?: boolean;
  onInputApi?: (api: TerminalInputApi | null) => void;
  onInputState?: (state: TerminalInputState) => void;
}) {
  const host = useRef<HTMLDivElement>(null);
  const scrollRef = useRef<HTMLDivElement>(null);
  const termRef = useRef<Terminal | null>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const allowedRef = useRef(false);
  const connectionRef = useRef<Connection>("connecting");
  const writableRef = useRef(false);
  const writerRef = useRef(false);
  const reasonRef = useRef("");
  const hiddenRef = useRef(hidden);
  // Target mode of the request currently on the wire: null means no request is
  // in flight, false means a release is still awaiting its authoritative frame.
  // A release must never satisfy a later acquire, so acquire logic checks this.
  const modePendingTargetRef = useRef<boolean | null>(null);
  const wasHiddenRef = useRef(hidden);
  // The shared PTY is fitted once per terminal entry (mount, tab re-entry, or
  // first gaining the writer lease), not on every viewport change: a resize
  // changes the console for every attached window.
  const autoFitDoneRef = useRef(false);
  const autoFitTimer = useRef<number | undefined>(undefined);
  const modeWaiters = useRef<Array<(ok: boolean) => void>>([]);
  // Serializes sendInput calls: a caller that already holds the input lock must
  // finish writing before another caller may write to the same PTY.
  const sendInFlightRef = useRef(false);
  const modeTimer = useRef<number | undefined>(undefined);
  // Bounded reconnect after a relay-race rejection; see scheduleRetry below.
  const retryTimer = useRef<number | undefined>(undefined);
  const retryCount = useRef(0);
  // The automatic post-connect acquire may prompt once for a preempt. A user
  // click on the status row resets this so it can always ask again.
  const autoPromptedRef = useRef(false);
  const autoAcquiredRef = useRef(false);
  const [connection, setConnection] = useState<Connection>("connecting");
  const [writable, setWritable] = useState(false);
  const [writer, setWriter] = useState(false);
  const [reason, setReason] = useState("");
  const [modePending, setModePending] = useState(false);
  const [size, setSize] = useState<Size | null>(null);
  const [localSize, setLocalSize] = useState<Size>(DEFAULT_SIZE);
  const [viewportSize, setViewportSize] = useState<Size | null>(null);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    hiddenRef.current = hidden;
    if (hidden) autoFitDoneRef.current = false;
  }, [hidden]);

  // A terminal built while hidden sits at left:-10000px. When its tab becomes
  // visible the browser may not schedule a repaint for the offscreen canvas, so
  // refresh the row range once the new layout has settled.
  useEffect(() => {
    const becameVisible = wasHiddenRef.current && !hidden;
    wasHiddenRef.current = hidden;
    if (!becameVisible) return;
    autoFitDoneRef.current = false;
    const frame = window.requestAnimationFrame(() => {
      const term = termRef.current;
      if (term) term.refresh(0, term.rows - 1);
    });
    return () => window.cancelAnimationFrame(frame);
  }, [hidden]);

  useEffect(() => {
    autoFitDoneRef.current = false;
    window.clearTimeout(autoFitTimer.current);
  }, [attempt]);

  const settleMode = useCallback((ok: boolean) => {
    window.clearTimeout(modeTimer.current);
    modePendingTargetRef.current = null;
    setModePending(false);
    const waiters = modeWaiters.current;
    modeWaiters.current = [];
    for (const resolve of waiters) resolve(ok);
  }, []);

  // A WS close/error invalidates every lock bit synchronously: refs are the
  // source of truth for input gating and must not outlive the connection.
  const resetMode = useCallback(() => {
    allowedRef.current = false;
    writableRef.current = false;
    writerRef.current = false;
    reasonRef.current = "";
    autoAcquiredRef.current = false;
    setWritable(false);
    setWriter(false);
    setReason("");
    settleMode(false);
  }, [settleMode]);

  const updateConnection = useCallback((next: Connection) => {
    connectionRef.current = next;
    setConnection(next);
  }, []);

  useEffect(() => {
    const container = host.current;
    if (!container) return;
    let disposed = false;
    // Whether this mount ever completed a WebSocket upgrade. The bounded retry
    // below exists for the first upgrade racing the Runner relay; once a
    // connection was established, a later close is a real disconnect and is
    // surfaced as such (the user can reconnect from the terminal tools).
    let established = false;
    const epoch = sessionEpoch();
    const authSignal = sessionSignal();
    const current = () =>
      !disposed && sessionCurrent(epoch) && !authSignal.aborted;

    updateConnection("connecting");
    writableRef.current = false;
    writerRef.current = false;
    reasonRef.current = "";
    modePendingTargetRef.current = null;
    setWritable(false);
    setWriter(false);
    setReason("");
    setModePending(false);
    setSize(null);
    setLocalSize(DEFAULT_SIZE);

    const term = new Terminal({
      cols: DEFAULT_SIZE.cols,
      rows: DEFAULT_SIZE.rows,
      scrollback: 5000,
      fontSize: 13,
      fontFamily: '"Cascadia Mono", Consolas, "Courier New", monospace',
      cursorBlink: false,
      // Input stays disabled until the worker confirms this browser may write.
      disableStdin: true,
      theme: {
        background: "#09090b",
        foreground: "#e4e4e7",
        cursor: "#a78bfa",
        selectionBackground: "#3f3f46",
        scrollbarSliderBackground: "rgba(161, 161, 170, 0.35)",
        scrollbarSliderHoverBackground: "rgba(161, 161, 170, 0.55)",
        scrollbarSliderActiveBackground: "rgba(161, 161, 170, 0.75)",
      },
    });
    term.open(container);
    termRef.current = term;

    // xterm 6 keeps a synthetic scrollable element inside the terminal and, when
    // the wheel reaches the top/bottom of its scrollback, it does not consume the
    // event. Hand those boundary wheels back to the outer `.terminal-scroll`
    // (which can be vertically scrollable when the PTY is taller than the panel)
    // instead of swallowing them; inside the scrollback the handler returns true
    // and xterm keeps scrolling its own buffer.
    term.attachCustomWheelEventHandler((event) => {
      const scrollEl = scrollRef.current;
      if (!scrollEl || event.deltaY === 0) return true;
      if (scrollEl.scrollHeight <= scrollEl.clientHeight) return true;
      const buffer = term.buffer.active;
      const atTop = buffer.viewportY <= 0;
      const atBottom = buffer.viewportY >= buffer.baseY;
      if ((event.deltaY < 0 && atTop) || (event.deltaY > 0 && atBottom)) {
        return false;
      }
      return true;
    });

    const scheme = location.protocol === "https:" ? "wss" : "ws";
    const ws = new WebSocket(
      `${scheme}://${location.host}${remotePath ?? `/api/launches/${encodeURIComponent(launchId)}/terminal`}`,
    );
    ws.binaryType = "arraybuffer";
    wsRef.current = ws;

    // Keyboard and paste go to xterm first and leave here byte-for-byte.
    // Chunks are at most 16 KiB, so a large paste never trips the worker's
    // 64 KiB WebSocket read limit.
    term.onData((data) => {
      if (!current() || !allowedRef.current || ws.readyState !== WebSocket.OPEN)
        return;
      for (const chunk of chunkTerminalInput(data)) ws.send(chunk);
    });

    ws.onopen = () => {
      if (!current()) {
        ws.close();
        return;
      }
      established = true;
      retryCount.current = 0;
      // The shared PTY is never resized on connect. The worker's first size
      // frame reports its authoritative cols x rows, which this view mirrors.
      updateConnection("connected");
    };
    ws.onmessage = (event) => {
      if (!current()) return;
      if (typeof event.data !== "string") {
        term.write(new Uint8Array(event.data as ArrayBuffer));
        return;
      }
      const message: ControlFrame | null = parseControlFrame(event.data);
      if (!message) return;
      switch (message.type) {
        case FRAME_MODE: {
          const nextInteractive = message.writable && message.writer;
          const wasInteractive = allowedRef.current;
          writableRef.current = message.writable;
          writerRef.current = message.writer;
          allowedRef.current = nextInteractive;
          if (termRef.current) {
            termRef.current.options.disableStdin = !nextInteractive;
          }
          reasonRef.current =
            typeof message.reason === "string" ? message.reason : "";
          // Focus the terminal only when it is the visible surface; a hidden
          // terminal must not steal focus from the conversation composer.
          if (nextInteractive && !wasInteractive && !hiddenRef.current) {
            term.focus();
          }
          setWritable(message.writable);
          setWriter(message.writer);
          setReason(reasonRef.current);
          // Only the frame that answers the request in flight may settle it. A
          // release broadcast that arrives while an acquire is already queued
          // must not be mistaken for the acquire's answer.
          const pendingTarget = modePendingTargetRef.current;
          if (pendingTarget === null || message.writable === pendingTarget) {
            settleMode(nextInteractive);
          }
          break;
        }
        case FRAME_SIZE: {
          if (!message.cols || !message.rows) return;
          const next = { cols: message.cols, rows: message.rows };
          setSize(next);
          // The worker reports the size actually applied to the shared PTY;
          // mirror it so the view cannot claim a size the PTY does not have.
          // This is the only path besides an explicit request that may resize
          // the local xterm, so browser layout changes never desync the PTY.
          if (term.cols !== next.cols || term.rows !== next.rows) {
            term.resize(next.cols, next.rows);
          }
          setLocalSize({ cols: term.cols, rows: term.rows });
          break;
        }
      }
    };
    const probeAuthentication = () => {
      if (current())
        void checkStreamAuthentication().catch(() => {
          /* network loss is not an auth verdict */
        });
    };
    // A manual start mounts this view while the run is still initializing, but
    // the Runner registers its relay only once the execution reaches running.
    // The first upgrade can therefore race the relay and fail with 409. Retry
    // with bounded backoff instead of leaving a permanent "connection failed".
    // Only the initial upgrade is retried; see `established` above.
    const retryDelays = [500, 1000, 2000, 3000, 5000];
    const scheduleRetry = () => {
      if (!current() || retryTimer.current !== undefined) return;
      // The local terminal keeps its explicit reconnect button after a real
      // disconnect. The Hub terminal has no toolbar, so it reconnects itself.
      if (!compact && established) return;
      if (!compact && retryCount.current >= 10) return;
      const delay =
        retryDelays[Math.min(retryCount.current, retryDelays.length - 1)];
      retryCount.current += 1;
      retryTimer.current = window.setTimeout(() => {
        retryTimer.current = undefined;
        if (current()) setAttempt((value) => value + 1);
      }, delay);
    };
    ws.onclose = () => {
      if (!current()) return;
      resetMode();
      updateConnection(
        connectionRef.current === "failed" ? "failed" : "closed",
      );
      probeAuthentication();
      scheduleRetry();
    };
    ws.onerror = () => {
      if (!current()) return;
      resetMode();
      updateConnection("failed");
      probeAuthentication();
      scheduleRetry();
    };
    const abortStream = () => {
      // Logout/epoch change aborts the session signal; `ws.onclose` ignores
      // events once the identity is gone, so clear the lock state here.
      resetMode();
      updateConnection("closed");
      ws.close();
    };
    authSignal.addEventListener("abort", abortStream, { once: true });

    return () => {
      disposed = true;
      authSignal.removeEventListener("abort", abortStream);
      allowedRef.current = false;
      writableRef.current = false;
      writerRef.current = false;
      connectionRef.current = "closed";
      modePendingTargetRef.current = null;
      window.clearTimeout(modeTimer.current);
      window.clearTimeout(retryTimer.current);
      retryTimer.current = undefined;
      const waiters = modeWaiters.current;
      modeWaiters.current = [];
      for (const resolve of waiters) resolve(false);
      wsRef.current = null;
      ws.close();
      term.dispose();
      termRef.current = null;
    };
  }, [attempt, compact, launchId, remotePath, settleMode, updateConnection]);

  // The worker's mode frame is the only source of truth for interactivity; the
  // UI mirrors it instead of deciding locally.
  useEffect(() => {
    const interactive = connection === "connected" && writable && writer;
    allowedRef.current = interactive;
    if (termRef.current) termRef.current.options.disableStdin = !interactive;
  }, [connection, writable, writer]);


  // Observe only the visible scroll viewport. This never resizes the local
  // xterm or the PTY; it only feeds the "current view can/cannot show the whole
  // PTY" hint and gives an accurate target for the explicit resize action.
  useEffect(() => {
    const element = scrollRef.current;
    if (!element) return;
    const update = () => {
      const term = termRef.current;
      setViewportSize(term ? measureFitSize(element, term) : null);
    };
    update();
    const frame = window.requestAnimationFrame(update);
    const observer = new ResizeObserver(update);
    observer.observe(element);
    window.addEventListener("resize", update);
    return () => {
      window.cancelAnimationFrame(frame);
      observer.disconnect();
      window.removeEventListener("resize", update);
    };
  }, []);

  const sendControl = useCallback((message: unknown) => {
    const ws = wsRef.current;
    if (!ws || ws.readyState !== WebSocket.OPEN) return false;
    ws.send(JSON.stringify(message));
    return true;
  }, []);

  // Send one mode request and record its target so late/stale broadcast frames
  // cannot settle it. The authoritative mode frame clears the entry; the timer
  // only prevents a permanently stuck button if the worker dies mid-request.
  const requestMode = useCallback(
    (target: boolean, preempt = false, silent = false): boolean => {
      if (!sendControl(modeRequest(target, preempt))) return false;
      modePendingTargetRef.current = target;
      // The automatic acquire runs silently: its waiter still settles on the
      // worker's frame, but the UI does not flash "获取输入中" on every entry.
      if (!silent) setModePending(true);
      window.clearTimeout(modeTimer.current);
      modeTimer.current = window.setTimeout(() => settleMode(false), 3000);
      return true;
    },
    [sendControl, settleMode],
  );

  const toggleInput = useCallback(() => {
    if (modePendingTargetRef.current !== null) return;
    const next = remotePath ? !writerRef.current : !writableRef.current;
    requestMode(next);
  }, [remotePath, requestMode]);

  const acquireInput = useCallback(
    async (silent = false): Promise<boolean> => {
      // Connectivity is checked before the current hold state: an offline socket
      // must fail immediately, even if stale refs still claim the writer lease.
      if (connectionRef.current !== "connected") return false;
      if (writableRef.current && writerRef.current) return true;
      // A release already on the wire is not an answer to this acquire. Queue a
      // fresh `writable:true` request and wait for its own frame instead of
      // riding the upcoming `writable:false` broadcast to a false result.
      if (modePendingTargetRef.current !== true) {
        if (!requestMode(true, false, silent)) return false;
      }
      return new Promise<boolean>((resolve) => {
        modeWaiters.current.push(resolve);
      });
    },
    [requestMode],
  );

  // Acquire the writer lease; when another window holds it, offer to preempt.
  // The worker only moves the lease on an explicit `preempt` request, so a
  // plain acquire never silently takes input away from someone typing.
  const requestControl = useCallback(
    async (source: "auto" | "user" = "user"): Promise<boolean> => {
      if (connectionRef.current !== "connected") return false;
      if (writableRef.current && writerRef.current) return true;
      if (await acquireInput(source === "auto")) return true;
      if (connectionRef.current !== "connected" || !writableRef.current) {
        return false;
      }
      if (source === "auto") {
        if (autoPromptedRef.current) return false;
        autoPromptedRef.current = true;
      }
      if (
        typeof window === "undefined" ||
        !window.confirm("另一个窗口正在输入，是否抢占输入权？")
      ) {
        return false;
      }
      if (!requestMode(true, true)) return false;
      return new Promise<boolean>((resolve) => {
        modeWaiters.current.push(resolve);
      });
    },
    [acquireInput, requestMode],
  );

  const releaseInput = useCallback(() => {
    if (!writerRef.current) return;
    requestMode(false);
  }, [requestMode]);

  // Hub terminal: enable input by default as soon as the terminal is visible.
  // A hidden terminal (conversation/history tab) does not grab the lock.
  useEffect(() => {
    if (!compact || hidden || connection !== "connected") return;
    if (autoAcquiredRef.current) return;
    autoAcquiredRef.current = true;
    void requestControl("auto");
  }, [compact, hidden, connection, requestControl]);

  const sendInput = useCallback(
    async (text: string): Promise<{ ok: boolean; error?: string }> => {
      if (!text) return { ok: false, error: "输入为空" };
      // A single synchronous writer: several callers may race while acquiring the
      // input lock, and settleMode would otherwise fan the same text into the PTY.
      if (sendInFlightRef.current) {
        return { ok: false, error: "正在发送上一条输入，请稍候" };
      }
      if (connectionRef.current !== "connected") {
        return { ok: false, error: "终端未连接" };
      }
      sendInFlightRef.current = true;
      try {
        if (!(writableRef.current && writerRef.current)) {
          const acquired = await acquireInput();
          if (!acquired) {
            return {
              ok: false,
              error:
                reasonRef.current ||
                "无法获取输入锁，请检查是否有其他窗口正在输入",
            };
          }
        }
        const ws = wsRef.current;
        if (!ws || ws.readyState !== WebSocket.OPEN || !allowedRef.current) {
          return { ok: false, error: "终端连接已断开" };
        }
        const payload = text.endsWith("\r") ? text : `${text}\r`;
        for (const chunk of chunkTerminalInput(payload)) ws.send(chunk);
        return { ok: true };
      } finally {
        sendInFlightRef.current = false;
      }
    },
    [acquireInput],
  );

  const sendCtrlC = useCallback(() => {
    const ws = wsRef.current;
    if (!allowedRef.current || !ws || ws.readyState !== WebSocket.OPEN) return;
    ws.send(CTRL_C);
    termRef.current?.focus();
  }, []);

  // The only path that changes the shared PTY size: measure the visible scroll
  // viewport, send the request, and let the worker's size frame update the view.
  const applySize = useCallback(() => {
    const ws = wsRef.current;
    const element = scrollRef.current;
    const term = termRef.current;
    if (!ws || ws.readyState !== WebSocket.OPEN || !element || !term) return;
    const target = measureFitSize(element, term);
    if (!target) return;
    ws.send(JSON.stringify(sizeRequest(target.cols, target.rows)));
    term.focus();
  }, []);

  // Local terminal: fit the shared PTY once when the user enters the terminal.
  // The Hub terminal below follows viewport changes automatically instead.
  useEffect(() => {
    if (compact || hidden || connection !== "connected") return;
    if (autoFitDoneRef.current) return;
    window.clearTimeout(autoFitTimer.current);
    const timer = window.setTimeout(() => {
      autoFitDoneRef.current = true;
      if (!hiddenRef.current) applySize();
    }, 120);
    autoFitTimer.current = timer;
    return () => window.clearTimeout(timer);
  }, [compact, hidden, connection, applySize]);

  // Hub terminal: keep the shared PTY matched to the visible viewport. Only the
  // window holding input drives the size, so a read-only viewer cannot fight
  // the writer. The debounce absorbs scrollbar and layout jitter.
  useEffect(() => {
    if (!compact) return;
    if (hidden || connection !== "connected" || !writable || !writer) return;
    if (!viewportSize || !size) return;
    if (viewportSize.cols === size.cols && viewportSize.rows === size.rows) {
      return;
    }
    const timer = window.setTimeout(() => {
      if (hiddenRef.current) return;
      const element = scrollRef.current;
      const term = termRef.current;
      if (!element || !term) return;
      const target = measureFitSize(element, term);
      if (!target) return;
      if (target.cols === term.cols && target.rows === term.rows) return;
      applySize();
    }, 250);
    return () => window.clearTimeout(timer);
  }, [
    applySize,
    compact,
    connection,
    hidden,
    size,
    viewportSize,
    writable,
    writer,
  ]);

  const reconnect = useCallback(() => setAttempt((value) => value + 1), []);
  const interactive = connection === "connected" && writable && writer;
  // Windows non-overlay scrollbars appear/disappear by ~17px, which measureFitSize
  // turns into a cell/row jitter and used to leave `.needs-fit` permanently lit
  // right after "调整尺寸". Only flag a mismatch once it is beyond that noise.
  const viewportMismatch = measuredViewportMismatch(size, viewportSize);

  useEffect(() => {
    onInputState?.({ connection, writable, writer, reason, modePending });
  }, [connection, writable, writer, reason, modePending, onInputState]);

  useEffect(() => {
    if (!onInputApi) return;
    onInputApi({
      acquire: acquireInput,
      requestControl,
      release: releaseInput,
      send: sendInput,
      retry: reconnect,
    });
    return () => onInputApi(null);
  }, [
    acquireInput,
    onInputApi,
    reconnect,
    releaseInput,
    requestControl,
    sendInput,
  ]);

  return (
    <div
      className="live-terminal"
      data-testid="live-terminal"
      data-hidden={hidden ? "true" : "false"}
    >
      {!compact && (
        <div className="terminal-tools">
        <span
          className={`terminal-status ${connection}`}
          role="status"
          data-testid="terminal-status"
          title={reason || connectionLabels[connection]}
        >
          {connectionLabels[connection]}
          {connection === "connected"
            ? writable
              ? writer
                ? " · 网页输入已开启"
                : " · 另一个窗口正在输入"
              : " · 只读"
            : ""}
        </span>
        <span
          className="terminal-pty-size"
          data-testid="terminal-pty-size"
          title={
            size ? `共享 PTY：${size.cols} 列 × ${size.rows} 行` : undefined
          }
        >
          {size ? `共享 PTY ${size.cols}×${size.rows}` : "共享 PTY 尺寸未知"}
        </span>
        <div className="terminal-actions">
          <button
            type="button"
            role="switch"
            aria-checked={remotePath ? writer : writable}
            data-testid="input-toggle"
            disabled={connection !== "connected" || modePending}
            onClick={toggleInput}
            title={
              writable ? "切回只读，立即停止接受网页输入" : "显式开启网页输入"
            }
          >
            {remotePath
              ? writer
                ? "释放输入锁"
                : "获取输入锁"
              : writable
                ? "关闭网页输入"
                : "开启网页输入"}
          </button>
          <button
            type="button"
            data-testid="send-ctrl-c"
            disabled={!interactive}
            onClick={sendCtrlC}
            title={
              interactive
                ? "向共享 PTY 发送 0x03（Ctrl+C）"
                : "需先开启网页输入，且当前窗口持有输入权"
            }
          >
            发送 Ctrl+C
          </button>
          <button
            type="button"
            className={viewportMismatch ? "needs-fit" : undefined}
            data-testid="resize-terminal"
            data-cols={size?.cols}
            data-rows={size?.rows}
            disabled={connection !== "connected"}
            onClick={applySize}
            title={`${size ? `共享 PTY：${size.cols} 列 × ${size.rows} 行。` : ""}${
              viewportMismatch && viewportSize
                ? `当前可见视口约 ${viewportSize.cols}×${viewportSize.rows} 列/行，`
                : ""
            }按当前网页面板尺寸调整共享 PTY`}
          >
            调整尺寸
          </button>
          <button
            type="button"
            onClick={reconnect}
            data-testid="reconnect-terminal"
            aria-label="重新连接实时终端"
          >
            <RefreshCw size={14} aria-hidden />
            重连
          </button>
        </div>
      </div>
      )}
      <div className="terminal-scroll" ref={scrollRef} data-testid="terminal-scroll">
        <div
          ref={host}
          className="terminal-host"
          data-testid="terminal-host"
          data-local-cols={localSize.cols}
          data-local-rows={localSize.rows}
          aria-label={
            interactive ? "实时终端（可输入）" : "实时终端输出（只读）"
          }
        />
      </div>
    </div>
  );
}
