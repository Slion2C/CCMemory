import { test, expect } from "@playwright/test";
import {
  chunkTerminalInput,
  CTRL_C,
  INPUT_CHUNK_BYTES,
} from "../src/input";
import {
  FRAME_MODE,
  FRAME_REPLAY,
  FRAME_SIZE,
  INPUT_CHUNK_BYTES as PROTOCOL_CHUNK_BYTES,
  MAX_CLIENT_FRAME_BYTES,
  parseControlFrame,
  REPLAY_NOTICE,
  SIZE_NOTICE,
  sizeRequest,
} from "../src/protocol";

// Ticket #10: large pastes must not trip the worker's 64 KiB WebSocket read
// limit. These are the client-side guarantees the e2e exercises end to end.
test("大块粘贴按文档的 16 KiB 分片且不切断 UTF-8 码点", () => {
  const paste = "粘贴内容".repeat(8000); // 96 KiB of UTF-8
  const chunks = chunkTerminalInput(paste);

  expect(INPUT_CHUNK_BYTES).toBe(16 * 1024);
  expect(chunks.length).toBeGreaterThan(1);
  for (const chunk of chunks) {
    expect(chunk.length).toBeLessThanOrEqual(INPUT_CHUNK_BYTES);
  }
  const joined = Buffer.concat(chunks.map((chunk) => Buffer.from(chunk))).toString(
    "utf8",
  );
  expect(joined).toBe(paste);
});

test("上限小于单个码点时仍发送完整码点", () => {
  const chunks = chunkTerminalInput("😀", 1);
  expect(chunks).toHaveLength(1);
  expect(Buffer.from(chunks[0]).toString("utf8")).toBe("😀");
});

test("空输入不产生帧，Ctrl+C 就是 0x03", () => {
  expect(chunkTerminalInput("")).toHaveLength(0);
  expect(Array.from(CTRL_C)).toEqual([0x03]);
});

test("括号粘贴标记与控制字节原样通过分片", () => {
  const bracketed = "\x1b[200~粘贴内容\x1b[201~";
  const joined = Buffer.concat(
    chunkTerminalInput(bracketed, 8).map((chunk) => Buffer.from(chunk)),
  );
  expect(joined.equals(Buffer.from(bracketed, "utf8"))).toBe(true);
});


test("协议常量与帧类型只有一个 TS 来源，重放声明可被断言", () => {
  // web/src/protocol.ts mirrors internal/protocol/terminal/protocol.go; the input module
  // re-exports the chunk size instead of keeping a second literal.
  expect(PROTOCOL_CHUNK_BYTES).toBe(16 * 1024);
  expect(INPUT_CHUNK_BYTES).toBe(PROTOCOL_CHUNK_BYTES);
  expect(MAX_CLIENT_FRAME_BYTES).toBe(4 * PROTOCOL_CHUNK_BYTES);
  expect(REPLAY_NOTICE).toContain("1 MiB");
  expect(REPLAY_NOTICE).toContain("不是完整屏幕快照");
  expect(SIZE_NOTICE).toContain("不会自动跟随原生窗口");
  expect(SIZE_NOTICE).toContain("原生窗口拖拽");

  expect(parseControlFrame(JSON.stringify({ type: FRAME_MODE, writable: true, writer: true }))).toEqual({
    type: FRAME_MODE,
    writable: true,
    writer: true,
  });
  expect(parseControlFrame(JSON.stringify({ type: FRAME_SIZE, cols: 100, rows: 30 }))).toMatchObject({
    type: FRAME_SIZE,
    cols: 100,
    rows: 30,
  });
  expect(parseControlFrame(JSON.stringify({ type: FRAME_REPLAY, bytes: 12 }))).toMatchObject({
    type: FRAME_REPLAY,
    bytes: 12,
  });
  expect(parseControlFrame(JSON.stringify({ type: "future" }))).toBeNull();
  expect(parseControlFrame("not json")).toBeNull();
  expect(sizeRequest(80, 24)).toEqual({ type: FRAME_SIZE, cols: 80, rows: 24 });
});
