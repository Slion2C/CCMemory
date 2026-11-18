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
import {
  buildAttachmentPrompt,
  errorMessage,
  materializePromptAttachment,
  uploadPromptAttachment,
  type PromptAttachment,
} from "./hubAttachments";

type Draft = {
  id: string;
  file: File;
  preview: string;
  status: "uploading" | "ready" | "error";
  uploaded?: PromptAttachment;
  error?: string;
};

const IMAGE_TYPES = /^image\/(png|jpeg|webp|gif)$/i;
const MAX_IMAGE_BYTES = 10 * 1024 * 1024;
const MAX_IMAGES = 4;

function draftID(): string {
  return crypto.randomUUID?.() ?? `${Date.now()}-${Math.random()}`;
}

/** HubComposer writes into the same PTY the terminal owns. The worker's mode
 * frame remains the only authority for whether this browser may write. */
export default function HubComposer({
  state,
  api,
  sessionId,
  runId,
  onOpenTerminal,
}: {
  state: TerminalInputState;
  api: TerminalInputApi | null;
  sessionId: string;
  runId?: string;
  onOpenTerminal: () => void;
}) {
  const [text, setText] = useState("");
  const [drafts, setDrafts] = useState<Draft[]>([]);
  const [dragActive, setDragActive] = useState(false);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState("");
  const [error, setError] = useState("");
  const fileInput = useRef<HTMLInputElement>(null);
  const mounted = useRef(true);
  const previews = useRef<Set<string>>(new Set());

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      previews.current.forEach((url) => URL.revokeObjectURL(url));
      previews.current.clear();
    };
  }, []);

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

  const patchDraft = (id: string, patch: Partial<Draft>) => {
    setDrafts((current) =>
      current.map((draft) =>
        draft.id === id ? { ...draft, ...patch } : draft,
      ),
    );
  };

  const upload = async (draft: Draft) => {
    patchDraft(draft.id, { status: "uploading", error: "" });
    try {
      const uploaded = await uploadPromptAttachment(sessionId, draft.file);
      if (mounted.current) patchDraft(draft.id, { status: "ready", uploaded });
    } catch (cause) {
      if (mounted.current) {
        patchDraft(draft.id, {
          status: "error",
          error: errorMessage(cause, "图片上传失败"),
        });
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
      previews.current.add(preview);
      next.push({
        id: draftID(),
        file,
        preview,
        status: "uploading",
      });
    }
    if (!next.length) return;
    setDrafts((current) => [...current, ...next]);
    next.forEach((draft) => void upload(draft));
  };

  const removeDraft = (id: string) => {
    setDrafts((current) => {
      const draft = current.find((item) => item.id === id);
      if (draft) {
        URL.revokeObjectURL(draft.preview);
        previews.current.delete(draft.preview);
      }
      return current.filter((item) => item.id !== id);
    });
  };

  const send = async () => {
    if (!api || !canSend) return;
    if (drafts.length > 0 && !runId) {
      setError("当前没有可用的执行 Runner，无法写入图片");
      return;
    }
    setBusy(true);
    setError("");
    setNotice("");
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
      if (result.ok) {
        setText("");
        drafts.forEach((draft) => {
          URL.revokeObjectURL(draft.preview);
          previews.current.delete(draft.preview);
        });
        setDrafts([]);
        setNotice(
          paths.length ? "图片已写入 Runner，路径已发送" : "已写入终端",
        );
        window.setTimeout(() => setNotice(""), 3000);
      } else {
        setError(result.error || "发送失败");
      }
    } catch (cause) {
      setError(errorMessage(cause, "图片写入失败"));
    } finally {
      setBusy(false);
    }
  };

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
          placeholder="输入到运行中的终端，Enter 发送，Shift+Enter 换行；可拖入或粘贴图片"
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
      {dragActive && (
        <div className="hub-composer-drop" aria-hidden>
          松开以附加图片
        </div>
      )}
      <p className="hub-composer-hint">
        输入直接写入运行中的终端；对话记录同步后才会出现在上方。图片会保存到
        Runner 工作区，是否识别取决于 Agent 能力。
        {notice && ` ${notice}`}
      </p>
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
