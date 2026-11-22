import { useEffect, useRef, useState } from "react";
import {
  CornerDownLeft,
  ImagePlus,
  Lock,
  RefreshCw,
  Terminal,
  Unlock,
  X,
} from "lucide-react";
import type { TerminalInputApi, TerminalInputState } from "./LiveTerminal";
import type { PendingSendStart } from "./hubPendingMessages";
import {
  buildAttachmentPrompt,
  errorMessage,
  materializePromptAttachment,
  uploadPromptAttachment,
} from "./hubAttachments";
import {
  addHubDrafts,
  clearHubDraftAttachments,
  patchHubDraftAttachment,
  removeHubDraftAttachment,
  setHubDraftError,
  setHubDraftText,
  useHubDrafts,
  type HubDraftAttachment,
} from "./hubDrafts";

type Draft = HubDraftAttachment;

const IMAGE_TYPES = /^image\/(png|jpeg|webp|gif)$/i;
const MAX_IMAGE_BYTES = 10 * 1024 * 1024;
const MAX_IMAGES = 4;

function draftID(): string {
  return crypto.randomUUID?.() ?? `${Date.now()}-${Math.random()}`;
}

/** HubComposer writes into the same PTY the terminal owns. The worker's mode
 * frame remains the only authority for whether this browser may write.
 *
 * Draft text/images/errors live in the module-level `hubDrafts` store keyed by
 * session id: switching 对话/终端/历史 unmounts this component, and remounting
 * must restore exactly what the user had typed. Uploads are aborted when their
 * draft is removed or the composer unmounts; a remount restarts anything that
 * was still uploading. */
export default function HubComposer({
  state,
  api,
  sessionId,
  runId,
  empty = false,
  onOpenTerminal,
  onSendStart,
  onSendResult,
}: {
  state: TerminalInputState;
  api: TerminalInputApi | null;
  sessionId: string;
  runId?: string;
  /** No canonical history or pending echo yet: invite the first sentence. */
  empty?: boolean;
  onOpenTerminal: () => void;
  /** Fired synchronously on send, so the conversation page can echo the message
   * before the write reaches the PTY. */
  onSendStart?: (entry: PendingSendStart) => void;
  /** Fired once the write settles: ok=true carries the exact payload written to
   * the terminal; ok=false removes the local echo. */
  onSendResult?: (id: string, ok: boolean, finalText?: string) => void;
}) {
  const draftState = useHubDrafts(sessionId);
  const { text, drafts, error } = draftState;
  const [dragActive, setDragActive] = useState(false);
  const [busy, setBusy] = useState(false);
  const fileInput = useRef<HTMLInputElement>(null);
  const mounted = useRef(true);
  // One AbortController per in-flight image upload, keyed by draft id.
  const uploads = useRef<Map<string, AbortController>>(new Map());
  // Synchronous re-entry guard, matching ChatComposer. React state is async, so a
  // double Enter or a second click can arrive before `busy` disables the form.
  const inFlight = useRef(false);

  const setError = (message: string) => setHubDraftError(sessionId, message);
  const setText = (value: string) => setHubDraftText(sessionId, value);

  const patchDraft = (id: string, patch: Partial<Draft>) => {
    patchHubDraftAttachment(sessionId, id, patch);
  };

  const discardPreviews = (items: Draft[]) => {
    items.forEach((draft) => URL.revokeObjectURL(draft.preview));
  };

  const upload = async (draft: Draft) => {
    const controller = new AbortController();
    uploads.current.get(draft.id)?.abort();
    uploads.current.set(draft.id, controller);
    patchDraft(draft.id, { status: "uploading", error: "" });
    try {
      const uploaded = await uploadPromptAttachment(
        sessionId,
        draft.file,
        controller.signal,
      );
      if (uploads.current.get(draft.id) === controller) {
        uploads.current.delete(draft.id);
      }
      patchDraft(draft.id, { status: "ready", uploaded, error: "" });
    } catch (cause) {
      if (uploads.current.get(draft.id) === controller) {
        uploads.current.delete(draft.id);
      }
      // An abort means the draft was removed or the composer unmounted; the
      // store is then either already clean or intentionally kept for a remount
      // to retry. Never surface it as a hanging "uploading" draft error.
      if (controller.signal.aborted) return;
      if (mounted.current) {
        // A failed upload must not leave a dangling draft: drop it, revoke its
        // preview and show the reason so the user can pick the image again.
        const removed = removeHubDraftAttachment(sessionId, draft.id);
        if (removed) URL.revokeObjectURL(removed.preview);
        setError(errorMessage(cause, "图片上传失败"));
      }
    }
  };

  const addFiles = (files: FileList | File[]) => {
    setError("");
    const selected = Array.from(files).filter((file) =>
      IMAGE_TYPES.test(file.type),
    );
    if (selected.length !== Array.from(files).length) {
      setError("仅支持 PNG、JPEG、WebP、GIF 图片");
    }
    const room = Math.max(0, MAX_IMAGES - drafts.length);
    if (selected.length > room) {
      setError(`一次最多附加 ${MAX_IMAGES} 张图片`);
    }
    const next: Draft[] = [];
    let totalBytes = drafts.reduce((sum, draft) => sum + draft.file.size, 0);
    for (const file of selected.slice(0, room)) {
      if (file.size > MAX_IMAGE_BYTES) {
        setError(`${file.name} 超过 10 MiB`);
        continue;
      }
      if (totalBytes + file.size > 25 * 1024 * 1024) {
        setError("图片总大小不能超过 25 MiB");
        break;
      }
      totalBytes += file.size;
      const preview = URL.createObjectURL(file);
      next.push({
        id: draftID(),
        file,
        preview,
        status: "uploading",
      });
    }
    if (!next.length) return;
    addHubDrafts(sessionId, next);
    next.forEach((draft) => void upload(draft));
  };

  const removeDraft = (id: string) => {
    uploads.current.get(id)?.abort();
    uploads.current.delete(id);
    const removed = removeHubDraftAttachment(sessionId, id);
    if (removed) URL.revokeObjectURL(removed.preview);
  };

  const send = async () => {
    if (!api || !canSend || inFlight.current) return;
    if (drafts.length > 0 && !runId) {
      setError("当前没有可用的执行 Runner，无法写入图片");
      return;
    }
    const entry = {
      id: draftID(),
      text: text.trim() ? text : drafts.length ? "正在发送图片…" : "",
      sentAt: new Date().toISOString(),
    };
    let settled = false;
    inFlight.current = true;
    setBusy(true);
    setError("");
    onSendStart?.(entry);
    try {
      const paths: string[] = [];
      for (const draft of drafts) {
        if (!draft.uploaded) throw new Error("图片尚未上传完成");
        const path = await materializePromptAttachment(
          sessionId,
          draft.uploaded.sha256,
          runId ?? "",
          `att-${draft.id}`,
        );
        paths.push(path);
      }
      const payload = paths.length ? buildAttachmentPrompt(paths, text) : text;
      const result = await api.send(payload);
      settled = true;
      if (result.ok) {
        onSendResult?.(entry.id, true, payload);
        setText("");
        discardPreviews(clearHubDraftAttachments(sessionId));
      } else {
        onSendResult?.(entry.id, false);
        setError(result.error || "发送失败");
      }
    } catch (cause) {
      settled = true;
      onSendResult?.(entry.id, false);
      setError(errorMessage(cause, "图片写入失败"));
    } finally {
      if (!settled) onSendResult?.(entry.id, false);
      inFlight.current = false;
      setBusy(false);
    }
  };

  const connected = state.connection === "connected";
  const locked = connected && state.writable && state.writer;
  const uploading = drafts.some((draft) => draft.status === "uploading");
  const failed = drafts.some((draft) => draft.status === "error");
  const canSend =
    !!api &&
    !busy &&
    connected &&
    !uploading &&
    !failed &&
    (!!text.trim() || drafts.length > 0);

  useEffect(() => {
    mounted.current = true;
    // A remount may find drafts whose upload was aborted by the unmount; restart
    // them so the restored draft eventually becomes ready instead of hanging.
    for (const draft of getUploadsToResume()) {
      void upload(draft);
    }
    return () => {
      mounted.current = false;
      for (const controller of uploads.current.values()) controller.abort();
      uploads.current.clear();
    };
    // Resume exactly once per mount/session; `upload` deliberately reads the
    // current store snapshot at that moment.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sessionId]);

  function getUploadsToResume(): Draft[] {
    return getCurrentDrafts().filter(
      (draft) => draft.status === "uploading" && !uploads.current.has(draft.id),
    );
  }

  function getCurrentDrafts(): Draft[] {
    return draftState.drafts;
  }

  return (
    <div
      className={`hub-composer${dragActive ? " drag-active" : ""}`}
      data-testid="hub-composer"
      onDragOver={(event) => {
        if (!runId) return;
        event.preventDefault();
        setDragActive(true);
      }}
      onDragLeave={(event) => {
        if (event.currentTarget === event.target) setDragActive(false);
      }}
      onDrop={(event) => {
        event.preventDefault();
        setDragActive(false);
        if (!runId) {
          setError("会话运行中才能添加图片");
          return;
        }
        if (event.dataTransfer.files.length) addFiles(event.dataTransfer.files);
      }}
    >
      <div className="hub-composer-head">
        <span
          className={`hub-composer-connection ${state.connection}`}
          data-testid="hub-composer-status"
        >
          {state.connection === "connected"
            ? "终端已连接"
            : state.connection === "connecting"
              ? "正在连接终端…"
              : state.connection === "closed"
                ? "终端连接已断开"
                : "终端连接失败"}
        </span>
        <span
          className={`hub-composer-lock${locked ? " locked" : ""}`}
          data-testid="hub-input-lock"
        >
          {locked ? (
            <Unlock size={12} aria-hidden />
          ) : (
            <Lock size={12} aria-hidden />
          )}
          {state.modePending
            ? "正在获取输入锁…"
            : locked
              ? "输入锁已获取"
              : "输入锁未获取"}
        </span>
        {api && connected && !locked && (
          <button
            type="button"
            className="hub-composer-lock-button"
            data-testid="hub-composer-acquire"
            disabled={state.modePending || busy}
            onClick={() => void api.acquire()}
          >
            获取输入锁
          </button>
        )}
        {api && locked && (
          <button
            type="button"
            className="hub-composer-lock-button"
            data-testid="hub-composer-release"
            onClick={() => api.release()}
          >
            释放输入锁
          </button>
        )}
        {state.reason && !locked && (
          <span className="hub-composer-reason">{state.reason}</span>
        )}
        <button
          type="button"
          className="hub-composer-terminal"
          onClick={onOpenTerminal}
          data-testid="hub-composer-open-terminal"
        >
          <Terminal size={13} aria-hidden />
          打开终端
        </button>
        {!connected && api && (
          <button
            type="button"
            className="hub-composer-terminal"
            data-testid="hub-composer-retry"
            onClick={() => api.retry()}
          >
            <RefreshCw size={13} aria-hidden />
            重试连接
          </button>
        )}
      </div>
      {drafts.length > 0 && (
        <div className="hub-composer-attachments" aria-label="待发送图片">
          {drafts.map((draft) => (
            <div
              className={`hub-attachment ${draft.status}`}
              key={draft.id}
              data-testid="hub-composer-attachment"
            >
              <img src={draft.preview} alt={draft.file.name} />
              <div className="hub-attachment-meta">
                <span title={draft.file.name}>{draft.file.name}</span>
                <small>
                  {draft.status === "uploading"
                    ? "上传中…"
                    : draft.status === "error"
                      ? draft.error || "上传失败"
                      : `${Math.ceil(draft.file.size / 1024)} KB · 已就绪`}
                </small>
              </div>
              {draft.status === "error" && (
                <button
                  type="button"
                  className="hub-attachment-retry"
                  onClick={() => void upload(draft)}
                >
                  重试
                </button>
              )}
              <button
                type="button"
                className="hub-attachment-remove"
                aria-label={`移除 ${draft.file.name}`}
                onClick={() => removeDraft(draft.id)}
              >
                <X size={12} aria-hidden />
              </button>
            </div>
          ))}
        </div>
      )}
      <div className="hub-composer-row">
        <input
          ref={fileInput}
          type="file"
          accept="image/png,image/jpeg,image/webp,image/gif"
          multiple
          hidden
          data-testid="hub-composer-file"
          onChange={(event) => {
            if (event.target.files) addFiles(event.target.files);
            event.target.value = "";
          }}
        />
        <button
          type="button"
          className="hub-composer-attach"
          aria-label="添加图片"
          title="添加图片"
          data-testid="hub-composer-attach"
          disabled={busy || !connected || !runId}
          onClick={() => fileInput.current?.click()}
        >
          <ImagePlus size={16} aria-hidden />
        </button>
        <span className="chat-prompt" aria-hidden>
          ›
        </span>
        <textarea
          data-testid="hub-composer-input"
          rows={2}
          value={text}
          placeholder={
            empty
              ? "输入第一句话开始会话，Enter 发送，Shift+Enter 换行；可拖入或粘贴图片"
              : "输入到运行中的终端，Enter 发送，Shift+Enter 换行；可拖入或粘贴图片"
          }
          disabled={busy}
          onChange={(event) => setText(event.target.value)}
          onPaste={(event) => {
            const files = Array.from(event.clipboardData.files);
            if (!files.length) return;
            event.preventDefault();
            if (!runId) {
              setError("会话运行中才能添加图片");
              return;
            }
            addFiles(files);
          }}
          onKeyDown={(event) => {
            if (
              event.nativeEvent.isComposing ||
              event.nativeEvent.keyCode === 229
            )
              return;
            if (event.key === "Enter" && !event.shiftKey) {
              event.preventDefault();
              // Holding Enter must neither queue extra sends nor keep inserting
              // newlines, so the default is suppressed before the repeat check.
              if (event.repeat) return;
              void send();
            }
          }}
        />
        <button
          type="button"
          className="primary hub-composer-send"
          data-testid="hub-composer-send"
          disabled={!canSend}
          onClick={() => void send()}
        >
          <CornerDownLeft size={15} aria-hidden />
          {busy ? "发送中…" : "发送"}
        </button>
      </div>
      {runId && (
        <p className="hub-composer-hint">
          文本写入当前终端；图片先保存到 Runner
          工作区，再把路径随文本发送
        </p>
      )}
      {dragActive && (
        <div className="hub-composer-drop" aria-hidden>
          松开以附加图片
        </div>
      )}
      {error && (
        <p
          className="banner error"
          role="alert"
          data-testid="hub-composer-error"
        >
          {error}
        </p>
      )}
    </div>
  );
}
