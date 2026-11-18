import { api } from "./api";

type PickerState = {
  status: "pending" | "selected" | "canceled" | "failed";
  path?: string;
  error?: string;
};

/** Polls a picker ticket; the native dialog may stay open for minutes. */
export async function waitForDirectory(
  id: string,
  signal: AbortSignal,
): Promise<string | undefined> {
  const deadline = Date.now() + 10 * 60 * 1000;
  while (Date.now() < deadline) {
    const state = await api<PickerState>(
      `/pick-directory/${encodeURIComponent(id)}`,
      "GET",
      undefined,
      { signal },
    );
    if (state.status === "selected") return state.path;
    if (state.status === "canceled") return undefined;
    if (state.status === "failed")
      throw new Error(state.error || "无法打开目录选择器");
    await new Promise<void>((resolve, reject) => {
      const timer = window.setTimeout(() => {
        signal.removeEventListener("abort", onAbort);
        resolve();
      }, 500);
      const onAbort = () => {
        window.clearTimeout(timer);
        reject(new DOMException("Aborted", "AbortError"));
      };
      signal.addEventListener("abort", onAbort, { once: true });
    });
  }
  throw new Error("目录选择超时，请手动填写路径");
}

/** Opens the host's native folder chooser through the Local server. */
export async function pickDirectory(
  signal: AbortSignal,
): Promise<string | undefined> {
  const started = await api<{ id: string }>(
    "/pick-directory",
    "POST",
    {},
    { signal },
  );
  return waitForDirectory(started.id, signal);
}
