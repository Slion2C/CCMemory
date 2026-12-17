/**
 * Browser mirror of the terminal wire protocol in
 * `internal/protocol/terminal/protocol.go`; `docs/design/terminal.md` describes
 * both sides. Keep frame discriminators, bounds and the replay caveat in this
 * one module instead of repeating string literals in components.
 */

/** Rolling replay window the worker keeps and re-sends on attach. */
export const REPLAY_LIMIT = 1 << 20;

/**
 * The replay caveat, verbatim. It is the same sentence the worker sends in its
 * replay marker and the docs state: the browser receives recent raw output, not
 * a complete screen snapshot.
 */
export const REPLAY_NOTICE =
  "重连后补显最近 1 MiB 输出；这只是最近输出的重放，不是完整屏幕快照。";

/** Ticket #10: web and native sizes are independent and only moved on demand. */
export const SIZE_NOTICE =
  "网页尺寸不会自动跟随原生窗口拖拽，原生窗口拖拽也不会改变网页尺寸。调整浏览器窗口后，点击“调整尺寸”才会作用于共享 PTY。";

/** Browser-to-worker chunk size. Must stay at or below MAX_CLIENT_FRAME_BYTES/4. */
export const INPUT_CHUNK_BYTES = 16 * 1024;

/** Browser-to-service frame cap: four documented chunks. */
export const MAX_CLIENT_FRAME_BYTES = 4 * INPUT_CHUNK_BYTES;

/** Browser-requested PTY sizes are clamped to these bounds by the worker. */
export const MIN_COLS = 20;
export const MAX_COLS = 400;
export const MIN_ROWS = 5;
export const MAX_ROWS = 200;

export const FRAME_MODE = "mode";
export const FRAME_SIZE = "size";
export const FRAME_INPUT = "input";
export const FRAME_REPLAY = "replay";

/** Worker's authoritative answer for one browser. Browsers may set `preempt`
 * when asking to take the single-writer lease from another attached window. */
export type ModeFrame = {
  type: "mode";
  writable: boolean;
  writer: boolean;
  reason?: string;
  preempt?: boolean;
};

/** The size actually applied to the shared PTY. */
export type SizeFrame = {
  type: "size";
  cols: number;
  rows: number;
};

/** Describes the raw replay bytes that follow the marker. */
export type ReplayFrame = {
  type: "replay";
  limit: number;
  bytes: number;
  dropped: number;
  notice: string;
};

/** Text fallback for browser input; `data` is base64. */
export type InputFrame = {
  type: "input";
  data: string;
};

export type ControlFrame = ModeFrame | SizeFrame | ReplayFrame;

/**
 * Parse a worker control frame. Unknown or malformed text frames return null so
 * callers ignore them; binary output is never parsed here.
 */
export function parseControlFrame(data: string): ControlFrame | null {
  let value: unknown;
  try {
    value = JSON.parse(data);
  } catch {
    return null;
  }
  if (typeof value !== "object" || value === null) return null;
  const type = (value as { type?: unknown }).type;
  if (type === FRAME_MODE || type === FRAME_SIZE || type === FRAME_REPLAY) {
    return value as ControlFrame;
  }
  return null;
}

/** Build the explicit size request the user triggers, never a connect default. */
export function sizeRequest(cols: number, rows: number): SizeFrame {
  return { type: "size", cols, rows };
}

/** Build the explicit input-mode request the user triggers. */
export function modeRequest(writable: boolean, preempt = false): ModeFrame {
  return {
    type: "mode",
    writable,
    writer: false,
    ...(preempt ? { preempt: true } : {}),
  };
}
