/** Pure viewport-vs-PTY sizing rules for the live terminal.
 *
 * xterm and the browser use overlay scrollbars on some platforms and classic
 * ~17px scrollbars on others; measuring the visible viewport can therefore move
 * by about one cell/row between two layouts that are visually identical. The
 * "调整尺寸" hint must not oscillate because of that noise.
 */

export type TerminalSize = {
  cols: number;
  rows: number;
};

/** A column difference of this many cells (or less) is scrollbar noise. */
export const COL_TOLERANCE = 2;
/** A row difference of this many rows (or less) is scrollbar noise. */
export const ROW_TOLERANCE = 1;

/** True only when the visible viewport cannot show the PTY beyond scrollbar noise. */
export function viewportMismatch(
  size: TerminalSize | null,
  viewport: TerminalSize | null,
): boolean {
  if (!size || !viewport) return false;
  return (
    Math.abs(size.cols - viewport.cols) > COL_TOLERANCE ||
    Math.abs(size.rows - viewport.rows) > ROW_TOLERANCE
  );
}
