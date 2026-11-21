import assert from "node:assert/strict";
import test from "node:test";

import { viewportMismatch } from "./terminalSizing.ts";

test("可见视口与共享 PTY 相同或只差滚动条抖动时不提示调整尺寸", () => {
  assert.equal(viewportMismatch({ cols: 100, rows: 30 }, { cols: 100, rows: 30 }), false);
  // Classic 17px scrollbars move the fitted width by ~1-2 cells and height by
  // at most one row; both are visually identical layouts.
  assert.equal(viewportMismatch({ cols: 100, rows: 30 }, { cols: 101, rows: 30 }), false);
  assert.equal(viewportMismatch({ cols: 100, rows: 30 }, { cols: 102, rows: 31 }), false);
  assert.equal(viewportMismatch({ cols: 100, rows: 30 }, { cols: 98, rows: 29 }), false);
});

test("超出滚动条抖动阈值时才提示调整尺寸", () => {
  assert.equal(viewportMismatch({ cols: 100, rows: 30 }, { cols: 103, rows: 30 }), true);
  assert.equal(viewportMismatch({ cols: 100, rows: 30 }, { cols: 100, rows: 32 }), true);
  assert.equal(viewportMismatch({ cols: 100, rows: 30 }, { cols: 97, rows: 30 }), true);
});

test("缺少任一尺寸时没有可比对的目标，不提示", () => {
  assert.equal(viewportMismatch(null, { cols: 100, rows: 30 }), false);
  assert.equal(viewportMismatch({ cols: 100, rows: 30 }, null), false);
});
