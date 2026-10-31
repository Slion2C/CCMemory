import { useState } from "react";
import { Check, Eye, EyeOff, Pencil, Star, X } from "lucide-react";
import { api, type Session } from "./api";

type Patch = Partial<Pick<Session, "title" | "favorite" | "hidden">>;

type Props = {
  session: Session;
  onSaved: (session: Session) => void;
  onError: (message: string) => void;
};

/**
 * Management controls for one session: inline rename, favorite and hide or
 * restore. The API returns the updated session, so the parent only has to
 * replace one row and the visible state stays authoritative.
 */
export default function SessionActions({ session, onSaved, onError }: Props) {
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState(session.title);
  const [busy, setBusy] = useState(false);

  const save = async (patch: Patch): Promise<boolean> => {
    setBusy(true);
    try {
      const updated = await api<Session>(
        `/sessions/${encodeURIComponent(session.key)}`,
        "PATCH",
        patch,
      );
      onSaved(updated);
      return true;
    } catch (cause) {
      onError(cause instanceof Error ? cause.message : String(cause));
      return false;
    } finally {
      setBusy(false);
    }
  };

  const submitTitle = async () => {
    if (await save({ title: draft.trim() })) setEditing(false);
  };

  const cancelEdit = () => {
    setDraft(session.title);
    setEditing(false);
  };

  if (editing) {
    return (
      <div className="session-actions editing" data-testid="rename-editor">
        <input
          aria-label="显示名称"
          aria-describedby="rename-length-hint"
          data-testid="rename-input"
          value={draft}
          autoFocus
          maxLength={200}
          onChange={(event) => setDraft(event.target.value)}
          onKeyDown={(event) => {
            if (event.key === "Enter") void submitTitle();
            if (event.key === "Escape") cancelEdit();
          }}
        />
        <span className="field-hint" id="rename-length-hint" data-testid="rename-hint">
          最多 200 字（服务端按字符数校验）
        </span>
        <button
          type="button"
          className="icon"
          disabled={busy}
          aria-label="保存显示名称"
          data-testid="rename-save"
          onClick={() => void submitTitle()}
        >
          <Check size={15} aria-hidden />
        </button>
        <button
          type="button"
          className="icon"
          disabled={busy}
          aria-label="取消重命名"
          onClick={cancelEdit}
        >
          <X size={15} aria-hidden />
        </button>
      </div>
    );
  }

  return (
    <div className="session-actions">
      <button
        type="button"
        data-testid="rename-button"
        aria-label="重命名会话"
        disabled={busy}
        onClick={() => {
          setDraft(session.title);
          setEditing(true);
        }}
      >
        <Pencil size={14} aria-hidden />
        重命名
      </button>
      <button
        type="button"
        className={session.favorite ? "active" : ""}
        data-testid="favorite-toggle"
        aria-pressed={session.favorite}
        aria-label={session.favorite ? "取消收藏" : "收藏会话"}
        disabled={busy}
        onClick={() => void save({ favorite: !session.favorite })}
      >
        <Star
          size={14}
          aria-hidden
          fill={session.favorite ? "currentColor" : "none"}
        />
        {session.favorite ? "已收藏" : "收藏"}
      </button>
      <button
        type="button"
        className={session.hidden ? "active" : ""}
        data-testid="hide-toggle"
        aria-pressed={session.hidden}
        aria-label={session.hidden ? "恢复会话" : "隐藏会话"}
        disabled={busy}
        onClick={() => void save({ hidden: !session.hidden })}
      >
        {session.hidden ? (
          <Eye size={14} aria-hidden />
        ) : (
          <EyeOff size={14} aria-hidden />
        )}
        {session.hidden ? "恢复" : "隐藏"}
      </button>
    </div>
  );
}
