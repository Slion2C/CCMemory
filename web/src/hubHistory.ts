import { api, type Message } from "./api";

// loadHubHistory reads the canonical Hub history window for one lineage. Both
// the raw history view and the conversation view use it so their paging and
// line decoding cannot drift apart.
//
// The Hub endpoint is cursor-based: `after` is the record count already read and
// each page carries a bounded number of synced records. A normal refresh must
// only fetch the records added since the previous window (`[loadedThrough,
// count)`) and append them, while paging backwards (the operator pressed
// "加载更早消息", so `limit` grew) only fetches the earlier records before the
// current window and prepends them. The caller passes its previous window so
// both components keep the same cursor contract.
export type HubHistoryWindow = {
  /** Stable identity so a window from another lineage is never merged. */
  id: string;
  messages: Message[];
  /** Absolute record count covered through the tail of this window. */
  loadedThrough: number;
  /** First record index still inside the window. */
  windowStart: number;
};

export function emptyHubHistory(id = ""): HubHistoryWindow {
  return { id, messages: [], loadedThrough: 0, windowStart: 0 };
}

type HistoryLine = { messages?: Message[] };

function decodeLines(lines: string[]): Message[] {
  const out: Message[] = [];
  for (const line of lines) {
    const row = JSON.parse(line) as HistoryLine;
    if (Array.isArray(row.messages)) out.push(...row.messages);
  }
  return out;
}

// readRange reads [after, through) in endpoint pages. `through` is the absolute
// record cursor this read must reach; a page whose through cursor does not
// advance ends the loop so a misbehaving server can never spin it forever.
async function readRange(
  id: string,
  after: number,
  through: number,
  signal?: AbortSignal,
): Promise<{ messages: Message[]; cursor: number }> {
  const messages: Message[] = [];
  let cursor = after;
  while (cursor < through) {
    const page = await api<{
      lines: string[];
      through?: { recordCount?: number };
    }>(
      `/hub/protocol/lineages/${encodeURIComponent(id)}/history?after=${cursor}`,
      "GET",
      undefined,
      { signal },
    );
    const lines = page.lines ?? [];
    if (!lines.length) break;
    messages.push(...decodeLines(lines));
    const reported = page.through?.recordCount;
    const advance =
      typeof reported === "number" && reported > cursor
        ? reported
        : cursor + lines.length;
    if (advance <= cursor) break;
    cursor = advance;
  }
  return { messages, cursor };
}

export async function loadHubHistory(
  id: string,
  count: number,
  limit: number,
  previous: HubHistoryWindow | null,
  signal?: AbortSignal,
): Promise<HubHistoryWindow> {
  const targetStart = Math.max(0, count - limit);
  const reusable =
    previous &&
    previous.id === id &&
    previous.loadedThrough <= count &&
    previous.windowStart <= previous.loadedThrough
      ? previous
      : null;
  if (!reusable) {
    const initial = await readRange(id, targetStart, count, signal);
    return {
      id,
      messages: initial.messages,
      loadedThrough: initial.cursor,
      windowStart: targetStart,
    };
  }
  let messages = reusable.messages;
  let loadedThrough = reusable.loadedThrough;
  let windowStart = reusable.windowStart;
  // New tail records first: this is the only request a normal history update
  // makes, so a live session never re-reads its whole window.
  if (count > loadedThrough) {
    const tail = await readRange(id, loadedThrough, count, signal);
    messages = [...messages, ...tail.messages];
    loadedThrough = tail.cursor;
  }
  // Only an explicit "load older" (a larger limit) moves the window backwards.
  if (targetStart < windowStart) {
    const older = await readRange(id, targetStart, windowStart, signal);
    messages = [...older.messages, ...messages];
    windowStart = targetStart;
  }
  return { id, messages, loadedThrough, windowStart };
}
