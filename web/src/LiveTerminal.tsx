import { useCallback, useEffect, useRef, useState } from "react";
import { RefreshCw } from "lucide-react";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";
import { chunkTerminalInput, CTRL_C } from "./input";

/** The replay caveat from the protocol: raw bytes, never a screen snapshot. */
export const REPLAY_NOTICE =
  "重连后补显最近 1 MiB 输出；这只是最近输出的重放，不是完整屏幕快照。";

/** Ticket #10: web and native sizes are independent and only moved on demand. */
export const SIZE_NOTICE =
  "网页尺寸不会自动跟随原生窗口拖拽，原生窗口拖拽也不会改变网页尺寸。调整浏览器窗口后，点击“调整尺寸”才会作用于共享 PTY。";

type Connection = "connecting" | "connected" | "closed" | "failed";

const connectionLabels: Record<Connection, string> = {
  connecting: "正在连接实时终端…",
  connected: "已连接",
  closed: "连接已断开，可重新连接",
  failed: "连接失败：终端可能尚未就绪或已退出",
};

type ControlMessage = {
  type?: string;
  writable?: boolean;
  writer?: boolean;
  reason?: string;
  cols?: number;
  rows?: number;
  bytes?: number;
};

type Size = { cols: number; rows: number };

// LiveTerminal is the browser view of the worker-owned PTY. Keyboard and paste
// bytes are forwarded unchanged (chunked under the WebSocket limit), input is
// only accepted after the worker's explicit mode frame and only by the single
// browser holding the writer lease, and the shared PTY size changes only when
// the user asks for it.
export default function LiveTerminal({ launchId }: { launchId: string }) {
  const host = useRef<HTMLDivElement>(null);
  const termRef = useRef<Terminal | null>(null);
  const fit = useRef<FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const allowedRef = useRef(false);
  const pendingTimer = useRef<number | undefined>(undefined);
  const [connection, setConnection] = useState<Connection>("connecting");
  const [writable, setWritable] = useState(false);
  const [writer, setWriter] = useState(false);
  const [reason, setReason] = useState("");
  const [modePending, setModePending] = useState(false);
  const [replayBytes, setReplayBytes] = useState<number | null>(null);
  const [size, setSize] = useState<Size | null>(null);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    const container = host.current;
    if (!container) return;

    setConnection("connecting");
    setWritable(false);
    setWriter(false);
    setReason("");
    setModePending(false);
    setReplayBytes(null);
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
      `${scheme}://${location.host}/api/launches/${encodeURIComponent(launchId)}/terminal`,
    );
    ws.binaryType = "arraybuffer";
    wsRef.current = ws;

    // Keyboard and paste go to xterm first and leave here byte-for-byte.
    // Chunks are at most 16 KiB, so a large paste never trips the worker's
    // 64 KiB WebSocket read limit.
    term.onData((data) => {
      if (!allowedRef.current || ws.readyState !== WebSocket.OPEN) return;
      for (const chunk of chunkTerminalInput(data)) ws.send(chunk);
    });

    ws.onopen = () => {
      setConnection("connected");
      try {
        fitAddon.fit();
      } catch {
        // Keep the existing size; the user can still press "调整尺寸".
      }
      // Align the shared PTY once per connection so the web view starts
      // consistent. Later size changes are explicit (the resize button).
      ws.send(
        JSON.stringify({ type: "size", cols: term.cols, rows: term.rows }),
      );
    };
    ws.onmessage = (event) => {
      if (typeof event.data !== "string") {
        term.write(new Uint8Array(event.data as ArrayBuffer));
        return;
      }
      try {
        const message = JSON.parse(event.data) as ControlMessage;
        if (message.type === "mode") {
          const nextInteractive =
            message.writable === true && message.writer === true;
          // Focus the terminal when this window just gained the input lease, so
          // the user can type right after enabling without an extra click.
          if (nextInteractive && !allowedRef.current) term.focus();
          setWritable(message.writable === true);
          setWriter(message.writer === true);
          setReason(typeof message.reason === "string" ? message.reason : "");
          setModePending(false);
        } else if (message.type === "replay") {
          setReplayBytes(message.bytes ?? 0);
        } else if (message.type === "size" && message.cols && message.rows) {
          const next = { cols: message.cols, rows: message.rows };
          setSize(next);
          // The worker applied this size to the shared PTY; mirror it so the
          // view cannot claim a size the PTY does not have.
          if (term.cols !== next.cols || term.rows !== next.rows) {
            term.resize(next.cols, next.rows);
          }
        }
      } catch {
        // Unknown control frames are ignored; the binary stream is unaffected.
      }
    };
    ws.onclose = () =>
      setConnection((current) => (current === "failed" ? current : "closed"));
    ws.onerror = () => setConnection("failed");

    return () => {
      allowedRef.current = false;
      wsRef.current = null;
      if (pendingTimer.current !== undefined) {
        window.clearTimeout(pendingTimer.current);
      }
      ws.close();
      term.dispose();
      termRef.current = null;
      fit.current = null;
    };
  }, [launchId, attempt]);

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

  const sendControl = useCallback((message: Record<string, unknown>) => {
    const ws = wsRef.current;
    if (!ws || ws.readyState !== WebSocket.OPEN) return false;
    ws.send(JSON.stringify(message));
    return true;
  }, []);

  const toggleInput = useCallback(() => {
    if (modePending) return;
    if (!sendControl({ type: "mode", writable: !writable })) return;
    setModePending(true);
    // The authoritative mode frame clears this; the timer only avoids a stuck
    // button if the worker connection dies mid-request.
    window.clearTimeout(pendingTimer.current);
    pendingTimer.current = window.setTimeout(() => setModePending(false), 3000);
  }, [writable, modePending, sendControl]);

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
    ws.send(JSON.stringify({ type: "size", cols: term.cols, rows: term.rows }));
    term.focus();
  }, []);

  const reconnect = useCallback(() => setAttempt((value) => value + 1), []);
  const interactive = connection === "connected" && writable && writer;
  const modeLabel = writable
    ? writer
      ? "网页输入已开启（你可以输入）"
      : "网页输入已开启（另一个窗口正在输入）"
    : "只读";

  return (
    <div className="live-terminal">
      <div className="terminal-tools">
        <span
          className={`terminal-status ${connection}`}
          role="status"
          data-testid="terminal-status"
        >
          {connectionLabels[connection]}
          {connection === "connected"
            ? writable
              ? " · 网页输入已开启"
              : " · 只读"
            : ""}
        </span>
        <div className="terminal-actions">
          <button
            type="button"
            role="switch"
            aria-checked={writable}
            data-testid="input-toggle"
            disabled={connection !== "connected" || modePending}
            onClick={toggleInput}
            title={writable ? "切回只读，立即停止接受网页输入" : "显式开启网页输入"}
          >
            {writable ? "关闭网页输入" : "开启网页输入"}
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
            disabled={connection !== "connected"}
            onClick={applySize}
            title="按当前网页面板尺寸调整共享 PTY（显式操作）"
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
      <div className="terminal-mode">
        <span data-testid="input-state" role="status">
          {modeLabel}
        </span>
        {size && (
          <span
            data-testid="terminal-size"
            data-cols={size.cols}
            data-rows={size.rows}
          >
            共享 PTY 尺寸：{size.cols} 列 × {size.rows} 行
          </span>
        )}
        {reason && (
          <span data-testid="terminal-mode-reason">{reason}</span>
        )}
      </div>
      <p className="terminal-note" data-testid="terminal-note">
        {REPLAY_NOTICE}
      </p>
      <p className="terminal-note size-note" data-testid="size-note">
        {SIZE_NOTICE}
      </p>
      <div className="terminal-replay-slot">
        {replayBytes !== null && (
          <p className="terminal-replay" data-testid="terminal-replay">
            已重放最近 {replayBytes} 字节输出；这不是完整屏幕快照。
          </p>
        )}
      </div>
      <div className="terminal-scroll">
        <div
          ref={host}
          className="terminal-host"
          data-testid="terminal-host"
          aria-label={interactive ? "实时终端（可输入）" : "实时终端输出（只读）"}
        />
      </div>
    </div>
  );
}
