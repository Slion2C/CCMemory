import { authorizedFetch } from "./api";

export type PromptAttachment = {
  sha256: string;
  name: string;
  size: number;
  mime: string;
};

const MAX_BYTES = 10 * 1024 * 1024;

function errorMessage(value: unknown, fallback: string): string {
  return value instanceof Error && value.message ? value.message : fallback;
}

async function attachmentRequest<T>(
  path: string,
  init: RequestInit,
): Promise<T> {
  // Same session gate as every other API call: logout/epoch changes abort the
  // request (including a 10 MiB upload) and a 401 reaches the app handler.
  const response = await authorizedFetch(path, init);
  if (!response.ok) {
    const body = (await response.json().catch(() => ({}))) as {
      error?: string;
    };
    throw new Error(body.error || `HTTP ${response.status}`);
  }
  return (await response.json()) as T;
}

export async function uploadPromptAttachment(
  sessionId: string,
  file: File,
  signal?: AbortSignal,
): Promise<PromptAttachment> {
  if (file.size > MAX_BYTES) throw new Error("单张图片不能超过 10 MiB");
  if (!/^image\/(png|jpeg|webp|gif)$/i.test(file.type)) {
    throw new Error("仅支持 PNG、JPEG、WebP、GIF 图片");
  }
  return attachmentRequest<PromptAttachment>(
    `/hub/sessions/${encodeURIComponent(sessionId)}/attachments`,
    {
      method: "POST",
      body: file,
      signal,
      headers: {
        "Content-Type": file.type,
        "X-Filename": encodeURIComponent(file.name || "image"),
      },
    },
  );
}

export async function materializePromptAttachment(
  sessionId: string,
  sha256: string,
  runId: string,
  requestId: string,
  signal?: AbortSignal,
): Promise<string> {
  const result = await attachmentRequest<{ path: string }>(
    `/hub/sessions/${encodeURIComponent(sessionId)}/attachments/${encodeURIComponent(sha256)}/materialize`,
    {
      method: "POST",
      body: JSON.stringify({ requestId, runId }),
      signal,
      headers: { "Content-Type": "application/json" },
    },
  );
  if (!result.path) throw new Error("Runner 没有返回图片路径");
  return result.path;
}

export function buildAttachmentPrompt(paths: string[], text: string): string {
  const lines = paths.map((path) => `- ${path}`).join("\n");
  const tail = text.trim();
  return [
    "用户附加了以下图片（Runner 本地路径）：",
    lines,
    tail ? `\n${tail}` : "",
    "请查看这些图片。",
  ]
    .filter((part) => part !== "")
    .join("\n");
}

export { errorMessage };
