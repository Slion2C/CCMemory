import { useState } from "react";

const PREVIEW_CHARS = 900;

/** Fold long text so one record cannot dominate the whole history view. The
 * original text stays available behind an explicit expand action. */
export default function FoldableText({
  text,
  previewLines = 8,
  className = "",
  testId,
}: {
  text: string;
  previewLines?: number;
  className?: string;
  testId?: string;
}) {
  const [open, setOpen] = useState(false);
  if (!text) return null;
  const lines = text.split("\n");
  const needsFold = lines.length > previewLines || text.length > PREVIEW_CHARS;
  const shown = open
    ? text
    : lines.slice(0, previewLines).join("\n").slice(0, PREVIEW_CHARS);
  return (
    <div className={`fold-text${className ? ` ${className}` : ""}`}>
      <pre className="fold-text-body">{shown}</pre>
      {needsFold && (
        <button
          type="button"
          className="fold-text-toggle"
          aria-expanded={open}
          data-testid={testId}
          onClick={() => setOpen((value) => !value)}
        >
          {open ? "收起" : `展开全文 · ${lines.length} 行 / ${text.length} 字`}
        </button>
      )}
    </div>
  );
}
