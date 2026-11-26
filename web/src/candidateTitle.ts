// Native adapters take the first user message as the session title. Agent
// harness prompts are sometimes one serialized request object, so the list
// shows the human field instead of raw JSON. Anything ambiguous falls back to
// the adapter's own title and never throws.
const REQUEST_KEYS = ["request", "prompt"];
const MAX_TITLE = 200;

type JsonString = { text: string; end: number; closed: boolean };

/** Decode one JSON string starting at its opening quote. A truncated tail
 * returns the partial text instead of failing the whole title. */
function readJsonString(raw: string, start: number): JsonString | null {
  let index = start + 1;
  let text = "";
  while (index < raw.length) {
    const char = raw[index];
    if (char === "\\") {
      const next = raw[index + 1];
      if (next === undefined) return { text, end: raw.length, closed: false };
      switch (next) {
        case '"':
          text += '"';
          index += 2;
          continue;
        case "\\":
          text += "\\";
          index += 2;
          continue;
        case "/":
          text += "/";
          index += 2;
          continue;
        case "b":
          text += "\b";
          index += 2;
          continue;
        case "f":
          text += "\f";
          index += 2;
          continue;
        case "n":
          text += "\n";
          index += 2;
          continue;
        case "r":
          text += "\r";
          index += 2;
          continue;
        case "t":
          text += "\t";
          index += 2;
          continue;
        case "u": {
          const hex = raw.slice(index + 2, index + 6);
          if (!/^[0-9a-fA-F]{4}$/.test(hex))
            return { text, end: raw.length, closed: false };
          text += String.fromCharCode(parseInt(hex, 16));
          index += 6;
          continue;
        }
        default:
          text += next;
          index += 2;
          continue;
      }
    }
    if (char === '"') return { text, end: index + 1, closed: true };
    text += char;
    index += 1;
  }
  return { text, end: raw.length, closed: false };
}

/** A harness title is JSON truncated to a fixed display length, so it no longer
 * parses. Recover the human field from the still-valid prefix by walking the
 * top-level object only (nested objects must not donate their own fields). */
function extractTruncatedJsonField(raw: string, keys: string[]): string | null {
  let depth = 0;
  let index = 0;
  while (index < raw.length) {
    const char = raw[index];
    if (char === '"') {
      const parsed = readJsonString(raw, index);
      if (!parsed) return null;
      if (depth === 1) {
        let cursor = parsed.end;
        while (cursor < raw.length && /\s/.test(raw[cursor])) cursor += 1;
        if (raw[cursor] === ":" && keys.includes(parsed.text)) {
          let valueStart = cursor + 1;
          while (valueStart < raw.length && /\s/.test(raw[valueStart]))
            valueStart += 1;
          if (raw[valueStart] === '"') {
            const value = readJsonString(raw, valueStart);
            if (value) {
              const text = value.text
                .replace(/…+\s*$/, "")
                .replace(/\s+/g, " ")
                .trim();
              if (text && text.length <= MAX_TITLE) return text;
              return null;
            }
          }
        }
      }
      index = parsed.end;
      continue;
    }
    if (char === "{" || char === "[") depth += 1;
    else if (char === "}" || char === "]") depth -= 1;
    index += 1;
  }
  return null;
}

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
  const parsed = parsedRequest(raw);
  if (parsed) return parsed;
  if (raw.startsWith("{")) {
    const recovered = extractTruncatedJsonField(raw, REQUEST_KEYS);
    if (recovered) return recovered;
  }
  return raw;
}
