import { useCallback, useEffect, useRef, useState } from "react";
import { X } from "lucide-react";
import { api, securityError, type AccessTokenMetadata, type AccessTokenPage, type CreatedAccessToken } from "./api";
import RepoScopePicker, { emptyRepoScope, scopePayload, scopeReady } from "./RepoScopePicker";
import { usePrivateDialog, usePrivateRequest, useRetryCooldown } from "./privateRequests";

const statusLabels = { active: "有效", revoked: "已撤销", expired: "已过期" };
/** Never retain the creation response in the metadata collection. */
function metadata(value: AccessTokenMetadata): AccessTokenMetadata {
  return { id: value.id, label: value.label, allowedRepos: [...value.allowedRepos], createdAt: value.createdAt,
    expiresAt: value.expiresAt, revokedAt: value.revokedAt, status: value.status };
}

export default function TokenDrawer({ onClose }: { onClose: () => void }) {
  const [tokens, setTokens] = useState<AccessTokenMetadata[]>([]);
  const [nextCursor, setNextCursor] = useState<string | undefined>(undefined);
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState(false);
  const [label, setLabel] = useState("");
  const [scope, setScope] = useState(emptyRepoScope);
  const [rawToken, setRawToken] = useState("");
  const [confirmId, setConfirmId] = useState("");
  const [error, setError] = useState("");
  const listRequest = usePrivateRequest();
  const mutation = usePrivateRequest();
  const mutating = useRef(false);
  const cooldown = useRetryCooldown();
  const close = () => {
    listRequest.cancel();
    mutation.cancel();
    setRawToken("");
    setConfirmId("");
    onClose();
  };
  const dialog = usePrivateDialog(close);
  const { begin: beginList } = listRequest;
  const { apply: applyCooldown } = cooldown;
  const load = useCallback(async (cursor?: string) => {
    const request = beginList();
    setLoading(true);
    try {
      const params = new URLSearchParams({ limit: "50" });
      if (cursor) params.set("cursor", cursor);
      const page = await api<AccessTokenPage>(`/auth/tokens?${params}`, "GET", undefined, { signal: request.signal });
      if (!request.current()) return;
      const rows = page.tokens.map(metadata);
      setTokens((previous) => cursor ? [...previous.filter((item) => !rows.some((row) => row.id === item.id)), ...rows] : rows);
      setNextCursor(page.nextCursor || undefined);
      setError("");
    } catch (cause) {
      if (!request.current()) return;
      applyCooldown(cause);
      setError(securityError(cause, "无法读取访问令牌列表。"));
    } finally { if (request.current()) setLoading(false); }
  }, [beginList, applyCooldown]);
  useEffect(() => { void load(); }, [load]);

  const create = async () => {
    if (mutating.current || cooldown.remaining || !label.trim() || !scopeReady(scope)) return;
    mutating.current = true;
    const request = mutation.begin();
    setBusy(true);
    setRawToken("");
    setError("");
    try {
      const result = await api<CreatedAccessToken>("/auth/tokens", "POST", { label: label.trim(), ...scopePayload(scope) }, { signal: request.signal });
      if (!request.current()) return;
      if (typeof result.token !== "string" || result.token.length > 512 || !/^art_[A-Za-z0-9_-]+$/.test(result.token)) {
        setError("签发结果无法安全显示。请刷新列表并撤销未使用的令牌。");
        return;
      }
      setRawToken(result.token);
      setLabel("");
      setScope(emptyRepoScope());
      // Only explicit metadata refreshes go into the list; raw responses stay local.
      void load();
    } catch (cause) {
      if (!request.current()) return;
      cooldown.apply(cause);
      setError(securityError(cause, "无法签发访问令牌。"));
    } finally {
      mutating.current = false;
      if (request.current()) setBusy(false);
    }
  };
  const revoke = async (id: string) => {
    if (mutating.current || cooldown.remaining || confirmId !== id) return;
    mutating.current = true;
    const request = mutation.begin();
    setBusy(true);
    setError("");
    setRawToken("");
    try {
      await api(`/auth/tokens/${encodeURIComponent(id)}/revoke`, "POST", {}, { signal: request.signal });
      if (!request.current()) return;
      setConfirmId("");
      setTokens((previous) => previous.map((item) => item.id === id ? { ...item, status: "revoked" } : item));
    } catch (cause) {
      if (!request.current()) return;
      cooldown.apply(cause);
      setError(securityError(cause, "无法撤销访问令牌。"));
    } finally {
      mutating.current = false;
      if (request.current()) setBusy(false);
    }
  };
  return (
    <>
      <button className="new-session-backdrop" aria-label="关闭访问令牌管理" onClick={close} />
      <div ref={dialog} className="new-session-dialog token-drawer" role="dialog" aria-modal="true" aria-labelledby="tokens-title" tabIndex={-1}>
        <div className="new-session-head">
          <div><h2 id="tokens-title">访问令牌</h2><p>仅管理员可签发和撤销。令牌原文只显示一次，关闭后清除。</p></div>
          <button type="button" className="icon" aria-label="关闭" onClick={close}><X size={18} aria-hidden /></button>
        </div>
        <form className="new-session-form" onSubmit={(event) => { event.preventDefault(); void create(); }}>
          <label>令牌名称<input value={label} maxLength={80} disabled={busy} autoComplete="off" onChange={(event) => setLabel(event.target.value)} /></label>
          <RepoScopePicker value={scope} onChange={setScope} disabled={busy} />
          <button type="submit" className="primary" disabled={busy || cooldown.remaining > 0 || !label.trim() || !scopeReady(scope)}>{busy ? "正在处理…" : "签发访问令牌"}</button>
        </form>
        {rawToken && <section className="pairing-reveal" aria-label="新签发的访问令牌" data-testid="access-token-reveal">
          <p>请现在保存到安全位置；这里不会自动复制或持久保存。</p><code>{rawToken}</code>
          <button type="button" onClick={() => setRawToken("")}>隐藏并清除令牌</button>
        </section>}
        {error && <p className="banner error" role="alert">{error}</p>}
        {cooldown.remaining > 0 && <p role="status">请等待 {cooldown.remaining} 秒后再操作。</p>}
        <div className="token-list-toolbar"><h3>已签发令牌</h3><button type="button" disabled={loading || busy || cooldown.remaining > 0} onClick={() => { setConfirmId(""); void load(); }}>刷新列表</button></div>
        <ul className="device-list" aria-label="访问令牌列表">
          {tokens.map((item) => <li className="device-card" key={item.id}>
            <header><strong>{item.label}</strong><span>{statusLabels[item.status] ?? "状态未知"}</span></header>
            <p>创建：{item.createdAt} · 过期：{item.expiresAt}</p>
            {item.revokedAt && <p>撤销：{item.revokedAt}</p>}
            <p>仓库：{item.allowedRepos.join("、")}</p>
            {item.status === "active" && (confirmId === item.id ? <div className="token-revoke-confirm">
              <p>撤销“{item.label}”后，该令牌及其派生网页登录会话将失效。</p>
              <button type="button" disabled={busy || cooldown.remaining > 0} onClick={() => void revoke(item.id)}>确认撤销令牌</button>
              <button type="button" disabled={busy} onClick={() => setConfirmId("")}>取消撤销</button>
            </div> : <button type="button" disabled={busy} onClick={() => setConfirmId(item.id)}>撤销令牌</button>)}
          </li>)}
          {!loading && tokens.length === 0 && <li className="device-empty">尚无访问令牌</li>}
        </ul>
        {loading && <p role="status">正在读取令牌元数据…</p>}
        {nextCursor && <button type="button" disabled={loading || busy || cooldown.remaining > 0} onClick={() => void load(nextCursor)}>加载下一页令牌</button>}
      </div>
    </>
  );
}
