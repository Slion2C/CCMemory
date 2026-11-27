import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Check,
  Copy,
  KeyRound,
  Plus,
  RefreshCw,
  Search,
  X,
} from "lucide-react";
import {
  api,
  securityError,
  type AccessTokenMetadata,
  type AccessTokenPage,
  type CreatedAccessToken,
} from "./api";
import RepoScopePicker, {
  emptyRepoScope,
  scopePayload,
  scopeReady,
} from "./RepoScopePicker";
import {
  usePrivateDialog,
  usePrivateRequest,
  useRetryCooldown,
} from "./privateRequests";
import {
  countTokens,
  filterTokens,
  formatAdminTime,
  formatScopeEntry,
  type TokenFilter,
} from "./adminDrawerModel";

const statusLabels = { active: "有效", revoked: "已撤销", expired: "已过期" };

/** Never retain the creation response in the metadata collection. */
function metadata(value: AccessTokenMetadata): AccessTokenMetadata {
  return {
    id: value.id,
    label: value.label,
    allowedRepos: [...value.allowedRepos],
    createdAt: value.createdAt,
    expiresAt: value.expiresAt,
    revokedAt: value.revokedAt,
    status: value.status,
  };
}

export default function TokenDrawer({ onClose }: { onClose: () => void }) {
  const [tokens, setTokens] = useState<AccessTokenMetadata[]>([]);
  const [nextCursor, setNextCursor] = useState<string | undefined>(undefined);
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState(false);
  const [filter, setFilter] = useState<TokenFilter>("all");
  const [query, setQuery] = useState("");
  const [label, setLabel] = useState("");
  const [scope, setScope] = useState(emptyRepoScope);
  const [rawToken, setRawToken] = useState("");
  const [confirmId, setConfirmId] = useState("");
  const [error, setError] = useState("");
  const [copied, setCopied] = useState(false);
  const [copyError, setCopyError] = useState("");
  const copyTimer = useRef<number | undefined>(undefined);
  const revealRef = useRef<HTMLElement>(null);
  const listRequest = usePrivateRequest();
  const mutation = usePrivateRequest();
  const mutating = useRef(false);
  const cooldown = useRetryCooldown();

  const clearCopyFeedback = useCallback(() => {
    if (copyTimer.current) {
      window.clearTimeout(copyTimer.current);
      copyTimer.current = undefined;
    }
    setCopied(false);
    setCopyError("");
  }, []);

  useEffect(() => () => clearCopyFeedback(), [clearCopyFeedback]);

  const clearRawToken = useCallback(() => {
    clearCopyFeedback();
    setRawToken("");
  }, [clearCopyFeedback]);

  const close = () => {
    listRequest.cancel();
    mutation.cancel();
    clearRawToken();
    setConfirmId("");
    onClose();
  };
  const dialog = usePrivateDialog(close);
  const { begin: beginList } = listRequest;
  const { apply: applyCooldown } = cooldown;

  const load = useCallback(
    async (cursor?: string) => {
      const request = beginList();
      setLoading(true);
      try {
        const params = new URLSearchParams({ limit: "50" });
        if (cursor) params.set("cursor", cursor);
        const page = await api<AccessTokenPage>(
          `/auth/tokens?${params}`,
          "GET",
          undefined,
          { signal: request.signal },
        );
        if (!request.current()) return;
        const rows = page.tokens.map(metadata);
        setTokens((previous) =>
          cursor
            ? [
                ...previous.filter(
                  (item) => !rows.some((row) => row.id === item.id),
                ),
                ...rows,
              ]
            : rows,
        );
        setNextCursor(page.nextCursor || undefined);
        setError("");
      } catch (cause) {
        if (!request.current()) return;
        applyCooldown(cause);
        setError(securityError(cause, "无法读取访问令牌列表。"));
      } finally {
        if (request.current()) setLoading(false);
      }
    },
    [beginList, applyCooldown],
  );

  useEffect(() => {
    void load();
  }, [load]);

  const create = async () => {
    if (
      mutating.current ||
      cooldown.remaining ||
      !label.trim() ||
      !scopeReady(scope)
    )
      return;
    mutating.current = true;
    const request = mutation.begin();
    setBusy(true);
    clearRawToken();
    setError("");
    try {
      const result = await api<CreatedAccessToken>(
        "/auth/tokens",
        "POST",
        { label: label.trim(), ...scopePayload(scope) },
        { signal: request.signal },
      );
      if (!request.current()) return;
      if (
        typeof result.token !== "string" ||
        result.token.length > 512 ||
        !/^art_[A-Za-z0-9_-]+$/.test(result.token)
      ) {
        setError("签发结果无法安全显示。请刷新列表并撤销未使用的令牌。");
        return;
      }
      setRawToken(result.token);
      setLabel("");
      setScope(emptyRepoScope());
      // Only explicit metadata refreshes go into the list; raw responses stay local.
      void load();
      requestAnimationFrame(() => {
        revealRef.current?.scrollIntoView({
          block: "nearest",
          behavior: "smooth",
        });
      });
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
    clearRawToken();
    try {
      await api(
        `/auth/tokens/${encodeURIComponent(id)}/revoke`,
        "POST",
        {},
        { signal: request.signal },
      );
      if (!request.current()) return;
      setConfirmId("");
      setTokens((previous) =>
        previous.map((item) =>
          item.id === id ? { ...item, status: "revoked" } : item,
        ),
      );
    } catch (cause) {
      if (!request.current()) return;
      cooldown.apply(cause);
      setError(securityError(cause, "无法撤销访问令牌。"));
    } finally {
      mutating.current = false;
      if (request.current()) setBusy(false);
    }
  };

  const copyToken = async () => {
    if (!rawToken) return;
    clearCopyFeedback();
    if (!navigator.clipboard?.writeText) {
      setCopyError("浏览器不允许剪贴板写入，请手动选中复制。");
      return;
    }
    try {
      await navigator.clipboard.writeText(rawToken);
      setCopied(true);
      copyTimer.current = window.setTimeout(() => {
        setCopied(false);
        copyTimer.current = undefined;
      }, 2400);
    } catch {
      setCopyError("无法写入剪贴板，请手动选中复制。");
    }
  };

  const counts = useMemo(() => countTokens(tokens), [tokens]);
  const visibleTokens = useMemo(
    () => filterTokens(tokens, filter, query),
    [tokens, filter, query],
  );

  return (
    <>
      <button
        className="new-session-backdrop"
        aria-label="关闭访问令牌管理"
        onClick={close}
      />
      <div
        ref={dialog}
        className="new-session-dialog admin-modal token-drawer"
        role="dialog"
        aria-modal="true"
        aria-labelledby="tokens-title"
        tabIndex={-1}
      >
        <div className="new-session-head admin-modal-head">
          <div className="admin-modal-title-group">
            <div className="admin-modal-title-row">
              <KeyRound size={18} aria-hidden />
              <h2 id="tokens-title">访问令牌</h2>
              <div className="admin-stat-strip" aria-label="令牌状态统计">
                <span className="admin-stat online">
                  有效 <strong>{counts.active}</strong>
                </span>
                {counts.revoked > 0 && (
                  <span className="admin-stat revoked">
                    已撤销 <strong>{counts.revoked}</strong>
                  </span>
                )}
                {counts.expired > 0 && (
                  <span className="admin-stat">
                    已过期 <strong>{counts.expired}</strong>
                  </span>
                )}
                {nextCursor && (
                  <span className="admin-stat muted">还有更多</span>
                )}
              </div>
            </div>
            <p>仅管理员可签发和撤销。令牌原文只显示一次，关闭后清除。</p>
          </div>
          <div className="admin-head-actions">
            <button
              type="button"
              className="icon"
              aria-label="关闭"
              onClick={close}
            >
              <X size={18} aria-hidden />
            </button>
          </div>
        </div>

        <div className="admin-modal-body">
          <section className="admin-modal-list-pane" aria-label="已签发令牌">
            <div className="admin-pane-head">
              <div className="token-list-toolbar">
                <h3>已签发令牌</h3>
                <button
                  type="button"
                  className="admin-refresh-button"
                  disabled={loading || busy || cooldown.remaining > 0}
                  onClick={() => {
                    setConfirmId("");
                    void load();
                  }}
                >
                  <RefreshCw
                    size={13}
                    className={loading ? "refreshing" : ""}
                    aria-hidden
                  />
                  刷新列表
                </button>
              </div>
              <div className="admin-filter-bar">
                <div
                  className="admin-filter-tabs"
                  role="group"
                  aria-label="令牌状态筛选"
                >
                  <button
                    type="button"
                    aria-pressed={filter === "all"}
                    onClick={() => setFilter("all")}
                  >
                    全部 <small>{counts.all}</small>
                  </button>
                  <button
                    type="button"
                    aria-pressed={filter === "active"}
                    onClick={() => setFilter("active")}
                  >
                    有效 <small>{counts.active}</small>
                  </button>
                  <button
                    type="button"
                    aria-pressed={filter === "revoked"}
                    onClick={() => setFilter("revoked")}
                  >
                    已撤销 <small>{counts.revoked}</small>
                  </button>
                  <button
                    type="button"
                    aria-pressed={filter === "expired"}
                    onClick={() => setFilter("expired")}
                  >
                    已过期 <small>{counts.expired}</small>
                  </button>
                </div>
                <label className="hub-search-field admin-search-field">
                  <Search size={13} aria-hidden />
                  <input
                    aria-label="搜索访问令牌"
                    placeholder="搜索令牌名称或授权仓库"
                    value={query}
                    onChange={(event) => setQuery(event.target.value)}
                  />
                  {query && (
                    <button
                      type="button"
                      className="hub-search-clear"
                      aria-label="清空令牌搜索"
                      onClick={() => setQuery("")}
                    >
                      <X size={12} aria-hidden />
                    </button>
                  )}
                </label>
              </div>
            </div>

            <ul className="device-list" aria-label="访问令牌列表">
              {visibleTokens.map((item) => {
                const scopes = item.allowedRepos.map(formatScopeEntry);
                return (
                  <li
                    className={`device-card admin-item-card is-${item.status}`}
                    key={item.id}
                    data-token-state={item.status}
                  >
                    <header className="admin-item-head">
                      <div className="admin-item-title">
                        <strong>{item.label}</strong>
                        <span className={`admin-status-badge ${item.status}`}>
                          {statusLabels[item.status] ?? "状态未知"}
                        </span>
                      </div>
                      {item.status === "active" && confirmId !== item.id && (
                        <button
                          type="button"
                          className="admin-subtle-danger"
                          disabled={busy}
                          onClick={() => setConfirmId(item.id)}
                        >
                          撤销令牌
                        </button>
                      )}
                    </header>

                    <div className="admin-meta-grid">
                      <span title={item.createdAt}>
                        创建 {formatAdminTime(item.createdAt)}
                      </span>
                      <span title={item.expiresAt}>
                        过期 {formatAdminTime(item.expiresAt)}
                      </span>
                      {item.revokedAt && (
                        <span title={item.revokedAt}>
                          撤销 {formatAdminTime(item.revokedAt)}
                        </span>
                      )}
                    </div>

                    <div className="admin-chip-section">
                      <span className="admin-chip-label">仓库</span>
                      <div className="admin-chip-list">
                        {scopes.map((entry) => (
                          <span
                            key={entry.title}
                            className={`admin-chip${entry.isAll ? " is-all" : ""}`}
                            title={entry.title}
                          >
                            {entry.label}
                          </span>
                        ))}
                      </div>
                    </div>

                    {item.status === "active" && confirmId === item.id && (
                      <div className="token-revoke-confirm">
                        <p>
                          撤销“{item.label}
                          ”后，该令牌及其派生网页登录会话将失效。
                        </p>
                        <div className="confirm-actions">
                          <button
                            type="button"
                            className="danger"
                            disabled={busy || cooldown.remaining > 0}
                            onClick={() => void revoke(item.id)}
                          >
                            确认撤销令牌
                          </button>
                          <button
                            type="button"
                            disabled={busy}
                            onClick={() => setConfirmId("")}
                          >
                            取消撤销
                          </button>
                        </div>
                      </div>
                    )}
                  </li>
                );
              })}
              {!loading && tokens.length === 0 && (
                <li className="device-empty">尚无访问令牌</li>
              )}
              {!loading && tokens.length > 0 && visibleTokens.length === 0 && (
                <li className="device-empty">
                  {nextCursor
                    ? "当前已加载列表中没有匹配的令牌，可点击下方加载下一页。"
                    : "当前筛选下没有匹配的访问令牌。"}
                </li>
              )}
            </ul>

            {loading && (
              <p className="new-session-note admin-list-status" role="status">
                正在读取令牌元数据…
              </p>
            )}
            {nextCursor && (
              <button
                type="button"
                className="admin-load-more"
                disabled={loading || busy || cooldown.remaining > 0}
                onClick={() => void load(nextCursor)}
              >
                加载下一页令牌
              </button>
            )}
          </section>

          <section className="admin-modal-form-pane" aria-label="签发新令牌">
            <div className="admin-pane-head">
              <h3>
                <Plus size={15} aria-hidden />
                签发新令牌
              </h3>
              <p className="new-session-note">
                用于授权协作者或只读/限定仓库的网页登录会话。
              </p>
            </div>

            {rawToken && (
              <section
                ref={revealRef}
                className="pairing-reveal"
                aria-label="新签发的访问令牌"
                data-testid="access-token-reveal"
              >
                <div className="reveal-head">
                  <strong>新访问令牌（仅显示一次）</strong>
                </div>
                <p>请现在保存到安全位置；这里不会自动复制或持久保存。</p>
                <code>{rawToken}</code>
                <div className="secret-actions">
                  <button
                    type="button"
                    className="primary"
                    onClick={() => void copyToken()}
                  >
                    {copied ? (
                      <>
                        <Check size={14} aria-hidden />
                        已复制令牌
                      </>
                    ) : (
                      <>
                        <Copy size={14} aria-hidden />
                        复制令牌
                      </>
                    )}
                  </button>
                  <button type="button" onClick={clearRawToken}>
                    隐藏并清除令牌
                  </button>
                </div>
                {copyError && (
                  <p className="new-session-note scope-error" role="status">
                    {copyError}
                  </p>
                )}
              </section>
            )}

            <form
              className="new-session-form"
              onSubmit={(event) => {
                event.preventDefault();
                void create();
              }}
            >
              <label>
                令牌名称
                <input
                  value={label}
                  maxLength={80}
                  disabled={busy}
                  autoComplete="off"
                  placeholder="例如：协作者 - 前端仓库"
                  onChange={(event) => setLabel(event.target.value)}
                />
              </label>
              <RepoScopePicker
                value={scope}
                onChange={setScope}
                disabled={busy}
              />
              <button
                type="submit"
                className="primary"
                disabled={
                  busy ||
                  cooldown.remaining > 0 ||
                  !label.trim() ||
                  !scopeReady(scope)
                }
              >
                {busy ? "正在处理…" : "签发访问令牌"}
              </button>
            </form>

            {error && (
              <p className="banner error" role="alert">
                {error}
              </p>
            )}
            {cooldown.remaining > 0 && (
              <p role="status" className="new-session-note">
                请等待 {cooldown.remaining} 秒后再操作。
              </p>
            )}
          </section>
        </div>
      </div>
    </>
  );
}
