/**
 * Browser-to-worker input chunking for the ticket #10 terminal protocol.
 *
 * The worker/service cap a single browser WebSocket message at 64 KiB
 * (maxClientFrame in internal/terminal/bridge.go). xterm's onData delivers a
 * whole keystroke or a whole paste as one string, so the client splits it into
 * INPUT_CHUNK_BYTES frames instead of disconnecting a large paste.
 *
 * Keep INPUT_CHUNK_BYTES in sync with the documented chunk size in
 * docs/local-terminal-protocol.md.
 */
export const INPUT_CHUNK_BYTES = 16 * 1024;

/** Ctrl+C as a terminal sends it: one raw 0x03 byte. */
export const CTRL_C: Uint8Array<ArrayBuffer> = new Uint8Array([0x03]);

/**
 * Encode terminal input as UTF-8 and split it into ordered WebSocket chunks.
 * Every chunk is at most `limit` bytes and never splits a multi-byte UTF-8
 * code point, so a Chinese paste survives the chunk boundaries byte-for-byte.
 */
export function chunkTerminalInput(
  data: string,
  limit = INPUT_CHUNK_BYTES,
): Uint8Array<ArrayBuffer>[] {
  const bytes = new TextEncoder().encode(data);
  if (bytes.length === 0) return [];
  const chunks: Uint8Array<ArrayBuffer>[] = [];
  let start = 0;
  while (start < bytes.length) {
    let end = Math.min(start + limit, bytes.length);
    if (end < bytes.length) {
      // 0b10xxxxxx is a UTF-8 continuation byte: back up to the code point
      // boundary. A single code point is at most four bytes.
      while (end > start && (bytes[end] & 0xc0) === 0x80) end--;
      if (end === start) end = Math.min(start + 4, bytes.length);
    }
    chunks.push(bytes.slice(start, end));
    start = end;
  }
  return chunks;
}
