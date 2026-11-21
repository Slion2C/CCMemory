import { api, type Message } from "./api";

// loadHubHistory reads the canonical Hub history window for one lineage. Both
// the raw history view and the conversation view use it so their paging and
// line decoding cannot drift apart.
export async function loadHubHistory(
  id: string,
  count: number,
  limit: number,
  signal?: AbortSignal,
): Promise<Message[]> {
  const start = Math.max(0, count - limit);
  const messages: Message[] = [];
  for (let after = start; after < count;) {
    const page = await api<{ lines: string[] }>(
      `/hub/protocol/lineages/${encodeURIComponent(id)}/history?after=${after}`,
      "GET",
      undefined,
      { signal },
    );
    if (!page.lines.length) break;
    for (const line of page.lines) {
      const row = JSON.parse(line) as { messages: Message[] };
      messages.push(...row.messages);
    }
    after += page.lines.length;
  }
  return messages;
}
