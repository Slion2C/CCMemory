import { useCallback, useEffect, useRef, useState } from "react";
import { RefreshCw } from "lucide-react";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";

/** The replay caveat from the ticket: raw bytes, never a screen snapshot. */
export const REPLAY_NOTICE =
  "重连后补显最近 1 MiB 输出；这只是最近输出的重放，不是完整屏幕快照。";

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
  cols?: number;
  rows?: number;
  bytes?: number;
};

// LiveTerminal is the read-only browser view of the worker-owned PTY. It never
// sends input: no xterm onData handler exists and the worker/service both drop
// input frames while the launch is read-only. Reconnecting replays the most
// recent 1 MiB of raw output, which is not a full screen snapshot.
export default function LiveTerminal({ launchId }: { launchId: string }) {
  const host = useRef<HTMLDivElement>(null);
  const fit = useRef<FitAddon | null>(null);
  const [connection, setConnection] = useState<Connection>("connecting");
  const [writable, setWritable] = useState(false);
  const [replayBytes, setReplayBytes] = useState<number | null>(null);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    const container = host.current;
    if (!container) return;

    setConnection("connecting");
    setWritable(false);
    setReplayBytes(null);

    const term = new Terminal({
      cols: 100,
      rows: 30,
      scrollback: 5000,
      fontSize: 13,
      fontFamily: '"Cascadia Mono", Consolas, "Courier New", monospace',
      cursorBlink: false,
      // Ticket #9 is read-only by protocol; the UI enforces it too.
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
    fit.current = fitAddon;
    const scheme = location.protocol === "https:" ? "wss" : "ws";
    const ws = new WebSocket(
      `${scheme}://${location.host}/api/launches/${encodeURIComponent(launchId)}/terminal`,
    );
    ws.binaryType = "arraybuffer";

    ws.onopen = () => setConnection("connected");
    ws.onmessage = (event) => {
      if (typeof event.data !== "string") {
        term.write(new Uint8Array(event.data as ArrayBuffer));
        return;
      }
      try {
        const message = JSON.parse(event.data) as ControlMessage;
        if (message.type === "mode") {
          setWritable(message.writable === true);
        } else if (message.type === "replay") {
          setReplayBytes(message.bytes ?? 0);
        } else if (message.type === "size" && message.cols && message.rows) {
          // Display hint from the worker PTY. Resizing the shared PTY belongs
          // to the follow-up ticket, so this stays local to xterm.
          term.resize(message.cols, message.rows);
        }
      } catch {
        // Unknown control frames are ignored; the binary stream is unaffected.
      }
    };
    ws.onclose = () =>
      setConnection((current) => (current === "failed" ? current : "closed"));
    ws.onerror = () => setConnection("failed");

    return () => {
      ws.close();
      term.dispose();
      fit.current = null;
    };
  }, [launchId, attempt]);

  // Keep the dark area fitted to the panel without touching the shared PTY.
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

  const reconnect = useCallback(() => setAttempt((value) => value + 1), []);

  return (
    <div className="live-terminal">
      <div className="terminal-tools">
        <span
          className={`terminal-status ${connection}`}
          role="status"
          data-testid="terminal-status"
        >
          {connectionLabels[connection]}
          {connection === "connected" ? (writable ? " · 可输入" : " · 只读") : ""}
        </span>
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
      <p className="terminal-note" data-testid="terminal-note">
        {REPLAY_NOTICE}
      </p>
      {replayBytes !== null && (
        <p className="terminal-replay" data-testid="terminal-replay">
          已重放最近 {replayBytes} 字节输出；这不是完整屏幕快照。
        </p>
      )}
      <div className="terminal-scroll">
        <div
          ref={host}
          className="terminal-host"
          data-testid="terminal-host"
          aria-label="实时终端输出（只读）"
        />
      </div>
    </div>
  );
}
