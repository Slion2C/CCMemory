import { useEffect, useState } from "react";

// CLI-style braille spinner. The frames are monospaced so the label never
// shifts while the cycle runs.
const FRAMES = ["⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"];
const FRAME_MS = 90;

/** A small animated activity glyph. It respects reduced-motion preferences. */
export default function ActivitySpinner() {
  const [reduced] = useState(
    () =>
      typeof window !== "undefined" &&
      window.matchMedia?.("(prefers-reduced-motion: reduce)").matches === true,
  );
  const [frame, setFrame] = useState(0);

  useEffect(() => {
    if (reduced) return;
    const timer = window.setInterval(
      () => setFrame((value) => (value + 1) % FRAMES.length),
      FRAME_MS,
    );
    return () => window.clearInterval(timer);
  }, [reduced]);

  return (
    <span className="activity-spinner" aria-hidden>
      {reduced ? "…" : FRAMES[frame]}
    </span>
  );
}
