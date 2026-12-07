import { useEffect, useRef, useState } from "react";
import { CornerDownLeft, Square, Terminal } from "lucide-react";
import {
  ApiError,
  sendTerminalInput,
  type Launch,
  type TurnState,
} from "./api";
import ActivitySpinner from "./ActivitySpinner";

type Props = {
  launch?: Launch;
  sessionKey?: string;
  activity?: TurnState;
  /** Switch the panel to the terminal tab, where the TUI owns the keyboard. */
  onSwitchToTerminal: () => void;
  /** Start the terminal from the chat view; the first prompt is sent when ready. */
  onStart?: () => Promise<unknown> | void;
};

function newID(): string {
  if (
    typeof crypto !== "undefined" &&
    typeof crypto.randomUUID === "function"
  ) {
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

/**
 * ChatComposer sends a prompt into the same PTY the terminal owns. It is not a
 * second Agent session: the server validates the launch state, encodes the
 * text as one bracketed paste and the TUI submits it. A launch that is not
 * running is read-only and points at the terminal instead.
 */
export default function ChatComposer({
  launch,
  sessionKey,
  activity,
  onSwitchToTerminal,
  onStart,
}: Props) {
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [queued, setQueued] = useState(false);
  const running =
    launch?.status === "running" &&
    Boolean(sessionKey) &&
    launch.key === sessionKey;
  const blocked = activity === "awaiting_approval";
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

  const send = async () => {
    if (!launch || inFlight.current || !running || blocked) return;
    const value = text.trim();
    if (!value) return;
    const delivery = receipt("prompt", value);
    inFlight.current = true;
    setBusy(true);
    setError("");
    try {
      await sendTerminalInput(launch.id, {
        id: delivery.id,
        kind: "prompt",
        text: value,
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
    if (!launch || inFlight.current || !running) return;
    const delivery = receipt("interrupt");
    inFlight.current = true;
    setBusy(true);
    setError("");
    try {
      await sendTerminalInput(launch.id, {
        id: delivery.id,
        kind: "interrupt",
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

  const startAndSend = async () => {
    const value = text.trim();
    if (!value || !onStart || busy) return;
    setQueued(true);
    setBusy(true);
    setError("");
    try {
      await onStart();
    } catch (cause) {
      setQueued(false);
      setError(cause instanceof ApiError ? cause.message : "启动失败，请重试");
    } finally {
      setBusy(false);
    }
  };

  useEffect(() => {
    if (!running || !queued || inFlight.current) return;
    setQueued(false);
    void send();
  }, [running, queued]);

  if (!running) {
    if (!onStart) {
      return (
        <div
          className="chat-composer readonly"
          data-testid="chat-composer-readonly"
        >
          <p>
            <span className="chat-prompt" aria-hidden>
              ›
            </span>
            这个会话还没有由 AgentRepo 启动的终端，因此不能在这里输入。
          </p>
          <button
            type="button"
            onClick={onSwitchToTerminal}
            data-testid="chat-open-terminal"
          >
            <Terminal size={15} aria-hidden />
            切到终端查看
          </button>
        </div>
      );
    }
    return (
      <div className="chat-composer" data-testid="chat-composer-start">
        <p className="chat-start-hint">
          <span className="chat-prompt" aria-hidden>
            ›
          </span>
          这个会话还没有由 AgentRepo 启动的终端。输入第一句话，发送后启动。
        </p>
        <div className="chat-input-row">
          <span className="chat-prompt" aria-hidden>
            ›
          </span>
          <textarea
            data-testid="chat-input"
            value={text}
            rows={2}
            placeholder="输入第一句话，发送后启动会话"
            disabled={busy}
            onChange={(event) => setText(event.target.value)}
            onKeyDown={(event) => {
              if (
                event.nativeEvent.isComposing ||
                event.nativeEvent.keyCode === 229
              )
                return;
              if (event.key === "Enter" && !event.shiftKey) {
                event.preventDefault();
                void startAndSend();
              }
            }}
          />
          <button
            type="button"
            className="primary chat-send"
            data-testid="chat-start-send"
            disabled={busy || text.trim() === ""}
            onClick={() => void startAndSend()}
          >
            <CornerDownLeft size={15} aria-hidden />
            启动并发送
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

  return (
    <div className="chat-composer" data-testid="chat-composer">
      <div className="chat-composer-status">
        <span
          className={`chat-activity ${activity ?? "idle"}`}
          data-testid="chat-activity"
        >
          {(activity === "running_tool" || activity === "thinking") && (
            <ActivitySpinner />
          )}
          {activityLabel(activity)}
        </span>
        {(activity === "running_tool" || activity === "thinking") && (
          <button
            type="button"
            className="chat-interrupt"
            data-testid="chat-interrupt"
            disabled={busy}
            onClick={() => void interrupt()}
          >
            <Square size={13} aria-hidden />
            中断
          </button>
        )}
      </div>
      {blocked && (
        <p className="chat-fence" role="alert" data-testid="chat-fence">
          Agent 正在等待终端里的权限确认。请切到终端处理，确认后回到这里继续。
        </p>
      )}
      <div className="chat-input-row">
        <span className="chat-prompt" aria-hidden>
          ›
        </span>
        <textarea
          data-testid="chat-input"
          value={text}
          rows={2}
          placeholder={
            blocked
              ? "等待终端确认，暂不能发送"
              : "询问 Agent，Enter 发送，Shift+Enter 换行"
          }
          disabled={busy || blocked}
          onChange={(event) => setText(event.target.value)}
          onKeyDown={(event) => {
            if (
              event.nativeEvent.isComposing ||
              event.nativeEvent.keyCode === 229
            )
              return;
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
          disabled={busy || blocked || text.trim() === ""}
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
