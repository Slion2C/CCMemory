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

export type TerminalConnection = "connecting" | "connected" | "closed" | "failed";

export type TerminalInputLock = {
  connection: TerminalConnection;
  writable: boolean;
  writer: boolean;
  holder: string;
  reason: string;
  modePending: boolean;
  remote: boolean;
  toggleInput: () => void;
  reconnect: () => void;
};

export function initialTerminalInputLock(remote: boolean): TerminalInputLock {
  return {
    connection: "connecting",
    writable: false,
    writer: false,
    holder: "",
    reason: "",
    modePending: false,
    remote,
    toggleInput: () => {},
    reconnect: () => {},
  };
}

const connectionLabels: Record<TerminalConnection, string> = {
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
  onInputLockChange,
}: {
  launchId: string;
  remotePath?: string;
  /** Kept mounted (and connected) while another tab is shown. */
  hidden?: boolean;
  onInputLockChange?: (lock: TerminalInputLock) => void;
}) {
  const host = useRef<HTMLDivElement>(null);
  const termRef = useRef<Terminal | null>(null);
  const fit = useRef<FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const allowedRef = useRef(false);
  const pendingTimer = useRef<number | undefined>(undefined);
  const autoRetries = useRef(0);
  const onLockChangeRef = useRef(onInputLockChange);
  onLockChangeRef.current = onInputLockChange;

  const [connection, setConnection] = useState<TerminalConnection>("connecting");
  const [writable, setWritable] = useState(false);
  const [writer, setWriter] = useState(false);
  const [holder, setHolder] = useState("");
  const [reason, setReason] = useState("");
  const [modePending, setModePending] = useState(false);
  const [size, setSize] = useState<Size | null>(null);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    autoRetries.current = 0;
  }, [launchId, remotePath]);

  useEffect(() => {
    const container = host.current;
    if (!container) return;
    let disposed = false;
    let opened = false;
    let retryTimer: number | undefined;
    const epoch = sessionEpoch();
    const authSignal = sessionSignal();
    const current = () => !disposed && sessionCurrent(epoch) && !authSignal.aborted;

    setConnection("connecting");
    setWritable(false);
    setWriter(false);
    setHolder("");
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
        background: "#17201e",
        foreground: "#e4ebe3",
        cursor: "#d2e9a7",
        selectionBackground: "#39514a",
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
      if (!current() || !allowedRef.current || ws.readyState !== WebSocket.OPEN) return;
      for (const chunk of chunkTerminalInput(data)) ws.send(chunk);
    });

    ws.onopen = () => {
      if (!current()) { ws.close(); return; }
      opened = true;
      autoRetries.current = 0;
      setConnection("connected");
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
          // Focus the terminal when this window just gained the input lease and
          // the terminal pane is visible.
          if (nextInteractive && !allowedRef.current && container.offsetParent !== null) {
            term.focus();
          }
          setWritable(message.writable);
          setWriter(message.writer);
          setHolder(nextInteractive && typeof message.holder === "string" ? message.holder : "");
          setReason(typeof message.reason === "string" ? message.reason : "");
          setModePending(false);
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
      if (current()) void checkStreamAuthentication().catch(() => { /* network loss is not an auth verdict */ });
    };
    const scheduleRelayWarmupRetry = () => {
      if (!remotePath || opened || autoRetries.current >= 5 || retryTimer !== undefined || !current()) return;
      autoRetries.current += 1;
      retryTimer = window.setTimeout(() => {
        retryTimer = undefined;
        if (current()) setAttempt((value) => value + 1);
      }, 600);
    };
    ws.onclose = () => {
      if (!current()) return;
      setWritable(false);
      setWriter(false);
      setHolder("");
      setModePending(false);
      setConnection((value) => value === "failed" ? value : "closed");
      probeAuthentication();
      scheduleRelayWarmupRetry();
    };
    ws.onerror = () => {
      if (!current()) return;
      setWritable(false);
      setWriter(false);
      setHolder("");
      setModePending(false);
      setConnection("failed");
      probeAuthentication();
      scheduleRelayWarmupRetry();
    };
    const abortStream = () => { allowedRef.current = false; ws.close(); };
    authSignal.addEventListener("abort", abortStream, { once: true });

    return () => {
      disposed = true;
      authSignal.removeEventListener("abort", abortStream);
      allowedRef.current = false;
      wsRef.current = null;
      if (pendingTimer.current !== undefined) {
        window.clearTimeout(pendingTimer.current);
      }
      if (retryTimer !== undefined) {
        window.clearTimeout(retryTimer);
      }
      ws.close();
      term.dispose();
      termRef.current = null;
      fit.current = null;
    };
  }, [launchId, remotePath, attempt]);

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
    if (modePending) return;
    if (!sendControl(modeRequest(remotePath ? !writer : !writable))) return;
    setModePending(true);
    // The authoritative mode frame clears this; the timer only avoids a stuck
    // button if the worker connection dies mid-request.
    window.clearTimeout(pendingTimer.current);
    pendingTimer.current = window.setTimeout(() => setModePending(false), 3000);
  }, [writable, writer, remotePath, modePending, sendControl]);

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

  const reconnect = useCallback(() => {
    autoRetries.current = 0;
    setAttempt((value) => value + 1);
  }, []);

  useEffect(() => {
    onLockChangeRef.current?.({
      connection,
      writable,
      writer,
      holder,
      reason,
      modePending,
      remote: Boolean(remotePath),
      toggleInput,
      reconnect,
    });
  }, [connection, writable, writer, holder, reason, modePending, remotePath, toggleInput, reconnect]);

  const interactive = connection === "connected" && writable && writer;

  return (
    <div className={`live-terminal${hidden ? " hidden" : ""}`}>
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
