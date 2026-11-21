// Native adapters take the first user message as the session title. Agent
// harness prompts are sometimes one serialized request object, so the list
// shows the human field instead of raw JSON. Anything ambiguous falls back to
// the adapter's own title and never throws.
const REQUEST_KEYS = ["request", "prompt"];
const MAX_TITLE = 200;

function parsedRequest(raw: string): string | null {
  if (!raw.startsWith("{")) return null;
  let value: unknown;
  try {
    value = JSON.parse(raw);
  } catch {
    return null;
  }
  if (!value || typeof value !== "object" || Array.isArray(value)) return null;
  const record = value as Record<string, unknown>;
  for (const key of REQUEST_KEYS) {
    const field = record[key];
    if (typeof field !== "string") continue;
    const text = field.trim();
    if (!text || text.length > MAX_TITLE) continue;
    return text;
  }
  return null;
}

/** Display title for one candidate row; the native key is the last resort. */
export function candidateTitle(title: string, nativeKey: string): string {
  const raw = (title ?? "").trim();
  if (!raw) return nativeKey;
  return parsedRequest(raw) ?? raw;
}
