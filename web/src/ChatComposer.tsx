import { useRef, useState } from "react";
import { CornerDownLeft, RefreshCw, Square, Terminal } from "lucide-react";
import {
  ApiError,
  sendTerminalInput,
  type Launch,
  type TurnState,
  type TerminalInput,
} from "./api";
import type { TerminalInputLock } from "./LiveTerminal";

type Props = {
  launch?: Pick<Launch, "id" | "status"> & Partial<Pick<Launch, "key">>;
  sessionKey?: string;
  activity?: TurnState;
  inputLock?: TerminalInputLock;
  sendInput?: (input: TerminalInput) => Promise<unknown>;
  readonlyReason?: string;
  showInterrupt?: boolean;
  showTerminalSwitch?: boolean;
  statusLabel?: string;
  /** Switch the panel to the terminal tab, where the TUI owns the keyboard. */
  onSwitchToTerminal: () => void;
};

function newID(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return crypto.randomUUID();
  }
  return `${Date.now()}-${Math.random().toString(16).slice(2)}`;
}

function activityLabel(activity?: TurnState): string {
  switch (activity) {
    case "thinking":
      return "思考中…";
    case "running_tool":
      return "执行工具…";
    case "awaiting_approval":
      return "等待终端确认";
    case "awaiting_input":
      return "等待回答";
    default:
      return "空闲";
  }
}

function lockStatusLabel(lock: TerminalInputLock): string {
  if (lock.connection === "connecting") return "正在连接实时终端…";
  if (lock.connection !== "connected") return "终端通道已断开";
  if (lock.writable) {
    return lock.writer ? "网页输入已开启" : "另一个窗口正在输入";
  }
  return "只读";
}

function lockPlaceholder(lock: TerminalInputLock): string {
  if (lock.connection === "connecting") return "正在连接实时终端输入锁…";
  if (lock.connection !== "connected") return "实时终端通道未连接，请点击上方“重连”";
  if (lock.writable && !lock.writer) {
    return lock.remote
      ? "另一个窗口正在持有输入锁；点击上方“获取输入锁”可接管输入"
      : "另一个窗口正在输入，当前窗口为只读模式";
  }
  return lock.remote
    ? "当前为只读模式，请先点击上方“获取输入锁”"
    : "当前为只读模式，请先点击上方“开启网页输入”";
}

/**
 * ChatComposer sends a prompt into the same PTY the terminal owns, under the
 * exact same single-writer input lock. While the session is read-only or locked
 * by another browser window, chat is read-only just like the terminal.
 */
export default function ChatComposer({
  launch,
  sessionKey,
  activity,
  inputLock,
  sendInput,
  readonlyReason,
  showInterrupt,
  showTerminalSwitch,
  statusLabel,
  onSwitchToTerminal,
}: Props) {
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const running =
    launch?.status === "running" &&
    (Boolean(sendInput) || (Boolean(sessionKey) && launch.key === sessionKey));
  const blocked = activity === "awaiting_approval" || activity === "awaiting_input";
  const lockConnected = inputLock ? inputLock.connection === "connected" : true;
  const lockAllowed =
    !inputLock ||
    (lockConnected && inputLock.writable && inputLock.writer && Boolean(inputLock.holder));

  // Keep the receipt across network/ambiguous failures. Retrying the same
  // action must not create a second delivery when the first response was lost.
  const pending = useRef(new Map<string, string>());
  const inFlight = useRef(false);
  const receipt = (kind: string, value = "") => {
    const key = JSON.stringify([launch?.id, kind, value]);
    let id = pending.current.get(key);
    if (!id) {
      id = newID();
      pending.current.set(key, id);
    }
    return { key, id };
  };
  const submit = (input: TerminalInput) =>
    sendInput ? sendInput(input) : sendTerminalInput(launch!.id, input);

  const send = async () => {
    if (!launch || inFlight.current || !running || blocked || !lockAllowed) return;
    const value = text.trim();
    if (!value) return;
    const delivery = receipt("prompt", value);
    inFlight.current = true;
    setBusy(true);
    setError("");
    try {
      await submit({
        id: delivery.id,
        kind: "prompt",
        text: value,
        inputHolder: inputLock?.holder,
        sessionKey,
      });
      pending.current.delete(delivery.key);
      setText("");
    } catch (cause) {
      setError(cause instanceof ApiError ? cause.message : "发送失败，请重试");
    } finally {
      inFlight.current = false;
      setBusy(false);
    }
  };

  const interrupt = async () => {
    if (!launch || inFlight.current || !running || !lockAllowed) return;
    const delivery = receipt("interrupt");
    inFlight.current = true;
    setBusy(true);
    setError("");
    try {
      await submit({
        id: delivery.id,
        kind: "interrupt",
        inputHolder: inputLock?.holder,
        sessionKey,
      });
      pending.current.delete(delivery.key);
    } catch (cause) {
      setError(cause instanceof ApiError ? cause.message : "中断失败，请重试");
    } finally {
      inFlight.current = false;
      setBusy(false);
    }
  };

  if (!running) {
    return (
      <div className="chat-composer readonly" data-testid="chat-composer-readonly">
        <p>{readonlyReason ?? "这个会话还没有由 AgentRepo 启动的终端，因此不能在这里输入。"}</p>
        <button type="button" onClick={onSwitchToTerminal} data-testid="chat-open-terminal">
          <Terminal size={15} aria-hidden />
          切到终端查看
        </button>
      </div>
    );
  }

  return (
    <div className="chat-composer" data-testid="chat-composer">
      <div className="chat-composer-status">
        <span className={`chat-activity ${activity ?? "idle"}`} data-testid="chat-activity">
          {statusLabel ?? activityLabel(activity)}
        </span>
        {inputLock && (
          <span
            className={`chat-lock-status ${lockAllowed ? "writable" : "readonly"}`}
            role="status"
            data-testid="chat-lock-status"
            title={inputLock.reason || undefined}
          >
            {lockStatusLabel(inputLock)}
          </span>
        )}
        <div className="chat-composer-actions">
          {inputLock && (
            <button
              type="button"
              role="switch"
              aria-checked={inputLock.remote ? inputLock.writer : inputLock.writable}
              data-testid="chat-input-toggle"
              disabled={!lockConnected || inputLock.modePending}
              onClick={inputLock.toggleInput}
              title={
                inputLock.writable
                  ? "切回只读，立即停止终端与对话输入"
                  : "显式获取输入权，终端与对话共用此输入锁"
              }
            >
              {inputLock.remote
                ? inputLock.writer
                  ? "释放输入锁"
                  : "获取输入锁"
                : inputLock.writable
                  ? "关闭网页输入"
                  : "开启网页输入"}
            </button>
          )}
          {inputLock && (inputLock.connection === "closed" || inputLock.connection === "failed") && (
            <button
              type="button"
              data-testid="chat-reconnect-terminal"
              onClick={inputLock.reconnect}
            >
              <RefreshCw size={13} aria-hidden />
              重连
            </button>
          )}
          {showTerminalSwitch && (
            <button type="button" onClick={onSwitchToTerminal} data-testid="chat-open-terminal">
              <Terminal size={15} aria-hidden />切到终端
            </button>
          )}
          {(showInterrupt || activity === "running_tool" || activity === "thinking") && (
            <button
              type="button"
              className="chat-interrupt"
              data-testid="chat-interrupt"
              disabled={busy || !lockAllowed}
              title={lockAllowed ? "向共享 PTY 发送中断（Ctrl+C）" : "需先持有输入锁"}
              onClick={() => void interrupt()}
            >
              <Square size={13} aria-hidden />
              中断
            </button>
          )}
        </div>
      </div>
      {blocked && (
        <p className="chat-fence" role="alert" data-testid="chat-fence">
          Agent 正在等待终端里的权限确认。请切到终端处理，确认后回到这里继续。
        </p>
      )}
      <div className="chat-input-row">
        <textarea
          data-testid="chat-input"
          value={text}
          rows={3}
          placeholder={
            blocked
              ? "等待终端确认，暂不能发送"
              : !lockAllowed && inputLock
                ? lockPlaceholder(inputLock)
                : "输入指令，Enter 发送，Shift+Enter 换行"
          }
          disabled={busy || blocked || !lockAllowed}
          onChange={(event) => setText(event.target.value)}
          onKeyDown={(event) => {
            if (event.nativeEvent.isComposing || event.nativeEvent.keyCode === 229) return;
            if (event.key === "Enter" && !event.shiftKey) {
              event.preventDefault();
              void send();
            }
          }}
        />
        <button
          type="button"
          className="primary chat-send"
          data-testid="chat-send"
          disabled={busy || blocked || !lockAllowed || text.trim() === ""}
          onClick={() => void send()}
        >
          <CornerDownLeft size={15} aria-hidden />
          发送
        </button>
      </div>
      {error && (
        <p className="banner error" role="alert" data-testid="chat-error">
          {error}
        </p>
      )}
    </div>
  );
}
