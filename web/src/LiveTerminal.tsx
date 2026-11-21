import { useCallback, useEffect, useRef, useState } from "react";
import { RefreshCw } from "lucide-react";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";
import { chunkTerminalInput, CTRL_C } from "./input";
import { checkStreamAuthentication } from "./api";
import { sessionCurrent, sessionEpoch, sessionSignal } from "./authView";
import {
  FRAME_MODE,
  FRAME_SIZE,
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

// LiveTerminal is the browser view of the worker-owned PTY. Keyboard and paste
// bytes are forwarded unchanged (chunked under the WebSocket limit), input is
// only accepted after the worker's explicit mode frame and only by the single
// browser holding the writer lease, and the shared PTY size changes only when
// the user asks for it.
export default function LiveTerminal({
  launchId,
  remotePath,
  hidden = false,
  onInputApi,
  onInputState,
}: {
  launchId: string;
  remotePath?: string;
  /** Keep the connection and xterm mounted while another tab is visible. */
  hidden?: boolean;
  onInputApi?: (api: TerminalInputApi | null) => void;
  onInputState?: (state: TerminalInputState) => void;
}) {
  const host = useRef<HTMLDivElement>(null);
  const termRef = useRef<Terminal | null>(null);
  const fit = useRef<FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const allowedRef = useRef(false);
  const connectionRef = useRef<Connection>("connecting");
  const writableRef = useRef(false);
  const writerRef = useRef(false);
  const reasonRef = useRef("");
  const hiddenRef = useRef(hidden);
  const modePendingRef = useRef(false);
  const modeWaiters = useRef<Array<(ok: boolean) => void>>([]);
  const modeTimer = useRef<number | undefined>(undefined);
  const pendingTimer = useRef<number | undefined>(undefined);
  const retryTimer = useRef<number | undefined>(undefined);
  const retryCount = useRef(0);
  const [connection, setConnection] = useState<Connection>("connecting");
  const [writable, setWritable] = useState(false);
  const [writer, setWriter] = useState(false);
  const [reason, setReason] = useState("");
  const [modePending, setModePending] = useState(false);
  const [size, setSize] = useState<Size | null>(null);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    hiddenRef.current = hidden;
  }, [hidden]);

  const settleMode = useCallback((ok: boolean) => {
    window.clearTimeout(modeTimer.current);
    modePendingRef.current = false;
    setModePending(false);
    const waiters = modeWaiters.current;
    modeWaiters.current = [];
    for (const resolve of waiters) resolve(ok);
  }, []);

  const updateConnection = useCallback((next: Connection) => {
    connectionRef.current = next;
    setConnection(next);
  }, []);

  useEffect(() => {
    const container = host.current;
    if (!container) return;
    let disposed = false;
    const epoch = sessionEpoch();
    const authSignal = sessionSignal();
    const current = () =>
      !disposed && sessionCurrent(epoch) && !authSignal.aborted;

    updateConnection("connecting");
    writableRef.current = false;
    writerRef.current = false;
    reasonRef.current = "";
    setWritable(false);
    setWriter(false);
    setReason("");
    setModePending(false);
    setSize(null);

    const term = new Terminal({
      cols: 100,
      rows: 30,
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
      },
    });
    const fitAddon = new FitAddon();
    term.loadAddon(fitAddon);
    term.open(container);
    try {
      fitAddon.fit();
    } catch {
      // The container may not be laid out yet; the ResizeObserver retries.
    }
    termRef.current = term;
    fit.current = fitAddon;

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
      updateConnection("connected");
      try {
        // Local layout only: the shared PTY is not touched on connect. The
        // worker's first "size" frame reports the PTY's current size and the
        // view mirrors it below; resizing is exclusively the user's action.
        fitAddon.fit();
      } catch {
        // Keep the existing size; the user can still press "调整尺寸".
      }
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
          if (nextInteractive && !allowedRef.current && !hiddenRef.current) {
            term.focus();
          }
          setWritable(message.writable);
          setWriter(message.writer);
          setReason(reasonRef.current);
          setModePending(false);
          settleMode(nextInteractive);
          break;
        }
        case FRAME_SIZE: {
          if (!message.cols || !message.rows) return;
          const next = { cols: message.cols, rows: message.rows };
          setSize(next);
          // The worker reports the size actually applied to the shared PTY;
          // mirror it so the view cannot claim a size the PTY does not have.
          if (term.cols !== next.cols || term.rows !== next.rows) {
            term.resize(next.cols, next.rows);
          }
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
    const retryDelays = [500, 1000, 2000, 3000, 5000];
    const scheduleRetry = () => {
      if (!current() || retryTimer.current !== undefined) return;
      if (retryCount.current >= 10) return;
      const delay =
        retryDelays[Math.min(retryCount.current, retryDelays.length - 1)];
      retryCount.current += 1;
      updateConnection("connecting");
      retryTimer.current = window.setTimeout(() => {
        retryTimer.current = undefined;
        if (current()) setAttempt((value) => value + 1);
      }, delay);
    };
    ws.onclose = () => {
      if (!current()) return;
      allowedRef.current = false;
      updateConnection(
        connectionRef.current === "failed" ? "failed" : "closed",
      );
      settleMode(false);
      probeAuthentication();
      scheduleRetry();
    };
    ws.onerror = () => {
      if (!current()) return;
      allowedRef.current = false;
      updateConnection("failed");
      settleMode(false);
      probeAuthentication();
      scheduleRetry();
    };
    const abortStream = () => {
      allowedRef.current = false;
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
      modePendingRef.current = false;
      window.clearTimeout(modeTimer.current);
      const waiters = modeWaiters.current;
      modeWaiters.current = [];
      for (const resolve of waiters) resolve(false);
      wsRef.current = null;
      if (pendingTimer.current !== undefined) {
        window.clearTimeout(pendingTimer.current);
      }
      ws.close();
      term.dispose();
      termRef.current = null;
      fit.current = null;
    };
  }, [attempt, launchId, remotePath, settleMode, updateConnection]);

  // The worker's mode frame is the only source of truth for interactivity; the
  // UI mirrors it instead of deciding locally.
  useEffect(() => {
    const interactive = connection === "connected" && writable && writer;
    allowedRef.current = interactive;
    if (termRef.current) termRef.current.options.disableStdin = !interactive;
  }, [connection, writable, writer]);

  // Keep the dark area fitted to the panel. This only changes the local view;
  // the PTY changes on the explicit resize action.
  useEffect(() => {
    const container = host.current;
    if (!container) return;
    const observer = new ResizeObserver(() => {
      try {
        fit.current?.fit();
      } catch {
        // Terminal already disposed.
      }
    });
    observer.observe(container);
    return () => observer.disconnect();
  }, []);

  const sendControl = useCallback((message: unknown) => {
    const ws = wsRef.current;
    if (!ws || ws.readyState !== WebSocket.OPEN) return false;
    ws.send(JSON.stringify(message));
    return true;
  }, []);

  const toggleInput = useCallback(() => {
    if (modePendingRef.current) return;
    const next = remotePath ? !writerRef.current : !writableRef.current;
    if (!sendControl(modeRequest(next))) return;
    modePendingRef.current = true;
    setModePending(true);
    // The authoritative mode frame clears this; the timer only avoids a stuck
    // button if the worker connection dies mid-request.
    window.clearTimeout(modeTimer.current);
    modeTimer.current = window.setTimeout(() => settleMode(false), 3000);
  }, [remotePath, sendControl, settleMode]);

  const acquireInput = useCallback(async (): Promise<boolean> => {
    if (writableRef.current && writerRef.current) return true;
    if (connectionRef.current !== "connected") return false;
    if (!modePendingRef.current) {
      const sent = sendControl(modeRequest(true));
      if (!sent) return false;
      modePendingRef.current = true;
      setModePending(true);
      window.clearTimeout(modeTimer.current);
      modeTimer.current = window.setTimeout(() => settleMode(false), 3000);
    }
    return new Promise<boolean>((resolve) => {
      modeWaiters.current.push(resolve);
    });
  }, [sendControl, settleMode]);

  const releaseInput = useCallback(() => {
    if (!writerRef.current) return;
    sendControl(modeRequest(false));
  }, [sendControl]);

  const sendInput = useCallback(
    async (text: string): Promise<{ ok: boolean; error?: string }> => {
      if (!text) return { ok: false, error: "输入为空" };
      if (connectionRef.current !== "connected") {
        return { ok: false, error: "终端未连接" };
      }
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
    },
    [acquireInput],
  );

  const sendCtrlC = useCallback(() => {
    const ws = wsRef.current;
    if (!allowedRef.current || !ws || ws.readyState !== WebSocket.OPEN) return;
    ws.send(CTRL_C);
    termRef.current?.focus();
  }, []);

  const applySize = useCallback(() => {
    const ws = wsRef.current;
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    try {
      fit.current?.fit();
    } catch {
      // Use the terminal's current size.
    }
    const term = termRef.current;
    if (!term) return;
    ws.send(JSON.stringify(sizeRequest(term.cols, term.rows)));
    term.focus();
  }, []);

  const reconnect = useCallback(() => setAttempt((value) => value + 1), []);
  const interactive = connection === "connected" && writable && writer;

  useEffect(() => {
    onInputState?.({ connection, writable, writer, reason, modePending });
  }, [connection, writable, writer, reason, modePending, onInputState]);

  useEffect(() => {
    if (!onInputApi) return;
    onInputApi({
      acquire: acquireInput,
      release: releaseInput,
      send: sendInput,
      retry: reconnect,
    });
    return () => onInputApi(null);
  }, [acquireInput, onInputApi, reconnect, releaseInput, sendInput]);

  return (
    <div className="live-terminal">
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
            data-testid="resize-terminal"
            data-cols={size?.cols}
            data-rows={size?.rows}
            disabled={
              connection !== "connected" || Boolean(remotePath && !interactive)
            }
            onClick={applySize}
            title={`${size ? `共享 PTY：${size.cols} 列 × ${size.rows} 行。` : ""}按当前网页面板尺寸调整共享 PTY`}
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
      <div className="terminal-scroll">
        <div
          ref={host}
          className="terminal-host"
          data-testid="terminal-host"
          aria-label={
            interactive ? "实时终端（可输入）" : "实时终端输出（只读）"
          }
        />
      </div>
    </div>
  );
}
