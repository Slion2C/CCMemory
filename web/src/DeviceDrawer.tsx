import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Check,
  Copy,
  KeyRound,
  RefreshCw,
  Search,
  Server,
  Terminal,
  X,
} from "lucide-react";
import { useLiveRefresh } from "./liveRefresh";
import { api, securityError, type DeviceInfo, type PairingCode } from "./api";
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
import RuntimeReplacement, {
  type ReplacementRequest,
} from "./RuntimeReplacement";
import {
  buildRunnerPairCommand,
  countDevices,
  deviceStatusKind,
  filterDevices,
  formatAdminTime,
  formatScopeEntry,
  type DeviceFilter,
} from "./adminDrawerModel";

type Props = {
  onClose: () => void;
  onOpenSession?: (lineageId: string) => void;
};

const statusLabels = {
  online: "在线",
  offline: "离线",
  revoked: "已撤销",
} as const;

/** Admin device management modal: two-column layout pairing the live Runner
 * list (with filters, capability/scope chips and replacement alerts) beside
 * one-time pairing code creation. */
export default function DeviceDrawer({ onClose, onOpenSession }: Props) {
  const [devices, setDevices] = useState<DeviceInfo[]>([]);
  const [replacements, setReplacements] = useState<ReplacementRequest[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [filter, setFilter] = useState<DeviceFilter>("all");
  const [query, setQuery] = useState("");
  const [name, setName] = useState("");
  const [pairing, setPairing] = useState<PairingCode>();
  const [busy, setBusy] = useState(false);
  const [scope, setScope] = useState(emptyRepoScope);
  const [revokeId, setRevokeId] = useState("");
  const [copiedTarget, setCopiedTarget] = useState<"" | "token" | "command">(
    "",
  );
  const [copyError, setCopyError] = useState("");
  const copyTimer = useRef<number | undefined>(undefined);
  const revealRef = useRef<HTMLDivElement>(null);
  const mutation = usePrivateRequest();
  const metadataRequest = usePrivateRequest();
  const { begin: beginMetadata } = metadataRequest;
  const mutating = useRef(false);
  const cooldown = useRetryCooldown();

  const clearCopyFeedback = useCallback(() => {
    if (copyTimer.current) {
      window.clearTimeout(copyTimer.current);
      copyTimer.current = undefined;
    }
    setCopiedTarget("");
    setCopyError("");
  }, []);

  useEffect(() => () => clearCopyFeedback(), [clearCopyFeedback]);

  const clearPairing = useCallback(() => {
    clearCopyFeedback();
    setPairing(undefined);
  }, [clearCopyFeedback]);

  const close = () => {
    mutation.cancel();
    metadataRequest.cancel();
    clearPairing();
    setRevokeId("");
    onClose();
  };
  const dialog = usePrivateDialog(close);

  const load = useCallback(
    async (isCurrent: () => boolean = () => true) => {
      const request = beginMetadata();
      setLoading(true);
      try {
        const [result, snapshot] = await Promise.all([
          api<{ devices: DeviceInfo[] }>("/hub/devices", "GET", undefined, {
            signal: request.signal,
          }),
          api<{ replacements?: ReplacementRequest[] }>(
            "/hub/protocol/snapshot",
            "GET",
            undefined,
            { signal: request.signal },
          ),
        ]);
        if (!isCurrent() || !request.current()) return;
        setDevices(result.devices ?? []);
        setReplacements(
          (snapshot.replacements ?? []).filter((item) => !item.usedAt),
        );
        setError("");
      } catch {
        if (!isCurrent() || !request.current()) return;
        setError("无法读取设备。");
      } finally {
        if (isCurrent() && request.current()) setLoading(false);
      }
    },
    [beginMetadata],
  );

  useLiveRefresh(load, "devices");

  const createPairing = async () => {
    if (mutating.current || cooldown.remaining || !scopeReady(scope)) return;
    mutating.current = true;
    const request = mutation.begin();
    setBusy(true);
    clearPairing();
    setError("");
    try {
      const result = await api<PairingCode>(
        "/hub/devices/pairing-tokens",
        "POST",
        {
          deviceName: name.trim(),
          ...scopePayload(scope),
        },
        { signal: request.signal },
      );
      if (!request.current()) return;
      if (
        typeof result.token !== "string" ||
        result.token.length > 512 ||
        !/^arp_[A-Za-z0-9_-]+$/.test(result.token)
      ) {
        setError("生成的配对码无法安全显示，请重新生成。");
        return;
      }
      setPairing(result);
      setName("");
      setScope(emptyRepoScope());
      requestAnimationFrame(() => {
        revealRef.current?.scrollIntoView({
          block: "nearest",
          behavior: "smooth",
        });
      });
    } catch (cause) {
      if (!request.current()) return;
      cooldown.apply(cause);
      setError(securityError(cause, "无法生成配对码。"));
    } finally {
      mutating.current = false;
      if (request.current()) setBusy(false);
    }
  };

  const revoke = async (id: string) => {
    if (mutating.current || cooldown.remaining || revokeId !== id) return;
    mutating.current = true;
    const request = mutation.begin();
    setBusy(true);
    setError("");
    try {
      await api(
        `/hub/devices/${encodeURIComponent(id)}/revoke`,
        "POST",
        {},
        { signal: request.signal },
      );
      if (!request.current()) return;
      setRevokeId("");
      await load();
    } catch (cause) {
      if (!request.current()) return;
      cooldown.apply(cause);
      setError(securityError(cause, "无法撤销设备。"));
    } finally {
      mutating.current = false;
      if (request.current()) setBusy(false);
    }
  };

  const copyText = async (text: string, target: "token" | "command") => {
    clearCopyFeedback();
    if (!navigator.clipboard?.writeText) {
      setCopyError("浏览器不允许剪贴板写入，请手动选中复制。");
      return;
    }
    try {
      await navigator.clipboard.writeText(text);
      setCopiedTarget(target);
      copyTimer.current = window.setTimeout(() => {
        setCopiedTarget("");
        copyTimer.current = undefined;
      }, 2400);
    } catch {
      setCopyError("无法写入剪贴板，请手动选中复制。");
    }
  };

  const counts = useMemo(() => countDevices(devices), [devices]);
  const visibleDevices = useMemo(
    () => filterDevices(devices, filter, query),
    [devices, filter, query],
  );
  const pairCommand = useMemo(
    () =>
      pairing
        ? buildRunnerPairCommand(window.location.origin, pairing.deviceName)
        : "",
    [pairing],
  );

  return (
    <>
      <button
        className="new-session-backdrop"
        aria-label="关闭设备管理"
        onClick={close}
      />
      <div
        ref={dialog}
        tabIndex={-1}
        className="new-session-dialog admin-modal device-drawer"
        role="dialog"
        aria-modal="true"
        aria-labelledby="devices-title"
      >
        <div className="new-session-head admin-modal-head">
          <div className="admin-modal-title-group">
            <div className="admin-modal-title-row">
              <Server size={18} aria-hidden />
              <h2 id="devices-title">设备</h2>
              <div className="admin-stat-strip" aria-label="设备状态统计">
                <span className="admin-stat online">
                  在线 <strong>{counts.online}</strong>
                </span>
                <span className="admin-stat">
                  离线 <strong>{counts.offline}</strong>
                </span>
                {counts.revoked > 0 && (
                  <span className="admin-stat revoked">
                    已撤销 <strong>{counts.revoked}</strong>
                  </span>
                )}
              </div>
            </div>
            <p>
              管理已配对的 Runner 执行设备，或生成 15 分钟内一次性有效的配对码。
            </p>
          </div>
          <div className="admin-head-actions">
            <button
              type="button"
              className="admin-refresh-button"
              disabled={loading || busy}
              onClick={() => void load()}
            >
              <RefreshCw
                size={14}
                className={loading ? "refreshing" : ""}
                aria-hidden
              />
              刷新
            </button>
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
          <section className="admin-modal-list-pane" aria-label="已配对设备">
            {replacements.length > 0 && (
              <div className="admin-replacement-stack">
                {replacements.map((request) => (
                  <RuntimeReplacement
                    key={request.id}
                    request={request}
                    onOpenSession={onOpenSession}
                    onConfirmed={() => load()}
                  />
                ))}
              </div>
            )}

            <div className="admin-pane-head">
              <h3>已配对设备</h3>
              <div className="admin-filter-bar">
                <div
                  className="admin-filter-tabs"
                  role="group"
                  aria-label="设备状态筛选"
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
                    aria-pressed={filter === "online"}
                    onClick={() => setFilter("online")}
                  >
                    在线 <small>{counts.online}</small>
                  </button>
                  <button
                    type="button"
                    aria-pressed={filter === "offline"}
                    onClick={() => setFilter("offline")}
                  >
                    离线 <small>{counts.offline}</small>
                  </button>
                  {counts.revoked > 0 && (
                    <button
                      type="button"
                      aria-pressed={filter === "revoked"}
                      onClick={() => setFilter("revoked")}
                    >
                      已撤销 <small>{counts.revoked}</small>
                    </button>
                  )}
                </div>
                <label className="hub-search-field admin-search-field">
                  <Search size={13} aria-hidden />
                  <input
                    aria-label="搜索设备"
                    placeholder="搜索名称、主机、Agent 或仓库"
                    value={query}
                    onChange={(event) => setQuery(event.target.value)}
                  />
                  {query && (
                    <button
                      type="button"
                      className="hub-search-clear"
                      aria-label="清空设备搜索"
                      onClick={() => setQuery("")}
                    >
                      <X size={12} aria-hidden />
                    </button>
                  )}
                </label>
              </div>
            </div>

            <ul className="device-list" aria-label="设备列表">
              {devices.length === 0 ? (
                <li className="device-empty">
                  {loading
                    ? "正在读取设备…"
                    : "还没有配对的设备，可在右侧生成一次性配对码接入 Runner。"}
                </li>
              ) : visibleDevices.length === 0 ? (
                <li className="device-empty">当前筛选下没有匹配的设备。</li>
              ) : (
                visibleDevices.map((device) => {
                  const kind = deviceStatusKind(device);
                  const env = [device.os, device.arch, device.hostname]
                    .filter(Boolean)
                    .join(" · ");
                  const agents = device.capabilities?.agents ?? [];
                  const scopes = (device.allowedRepos ?? []).map(
                    formatScopeEntry,
                  );
                  return (
                    <li
                      className={`device-card admin-item-card is-${kind}`}
                      key={device.id}
                      data-device-state={kind}
                    >
                      <header className="admin-item-head">
                        <div className="admin-item-title">
                          <strong>{device.name || device.id}</strong>
                          <span
                            className={`admin-status-badge ${kind} ${kind === "online" ? "device-online" : "device-offline"}`}
                          >
                            {statusLabels[kind]}
                          </span>
                        </div>
                        {kind !== "revoked" && revokeId !== device.id && (
                          <button
                            type="button"
                            className="admin-subtle-danger"
                            disabled={busy}
                            onClick={() => setRevokeId(device.id)}
                          >
                            撤销
                          </button>
                        )}
                      </header>

                      <div className="admin-meta-grid">
                        <span>{env || "环境尚未上报"}</span>
                        <span title={device.lastSeenAt || undefined}>
                          {device.lastSeenAt
                            ? `最近活跃 ${formatAdminTime(device.lastSeenAt)}`
                            : "尚未连入"}
                        </span>
                        {device.revokedAt && (
                          <span title={device.revokedAt}>
                            撤销于 {formatAdminTime(device.revokedAt)}
                          </span>
                        )}
                      </div>

                      <div className="admin-chip-section">
                        <span className="admin-chip-label">Agent</span>
                        <div className="admin-chip-list">
                          {agents.length === 0 ? (
                            <span className="admin-chip muted">
                              尚未上报能力
                            </span>
                          ) : (
                            agents.map((agent) => (
                              <span
                                key={agent.name}
                                className={`admin-chip ${agent.available ? "is-available" : "is-unavailable"}`}
                                title={
                                  agent.available
                                    ? agent.path || agent.name
                                    : `${agent.name} 不可用`
                                }
                              >
                                <span
                                  className="admin-chip-dot"
                                  aria-hidden="true"
                                />
                                {agent.name}
                                {agent.available && agent.version
                                  ? ` ${agent.version}`
                                  : !agent.available
                                    ? " 不可用"
                                    : ""}
                              </span>
                            ))
                          )}
                        </div>
                      </div>

                      {scopes.length > 0 && (
                        <div className="admin-chip-section">
                          <span className="admin-chip-label">范围</span>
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
                      )}

                      <div className="admin-tech-ids">
                        <code title={device.id}>ID: {device.id}</code>
                        {device.runtimeId && (
                          <code title={device.runtimeId}>
                            本次运行 {device.runtimeId}
                          </code>
                        )}
                      </div>

                      {kind !== "revoked" && revokeId === device.id && (
                        <div className="token-revoke-confirm">
                          <p>
                            确认撤销此设备？已有连接会断开，后续接入需重新授权。
                          </p>
                          <div className="confirm-actions">
                            <button
                              type="button"
                              className="danger"
                              disabled={busy || cooldown.remaining > 0}
                              onClick={() => void revoke(device.id)}
                            >
                              确认撤销设备
                            </button>
                            <button
                              type="button"
                              disabled={busy}
                              onClick={() => setRevokeId("")}
                            >
                              取消撤销
                            </button>
                          </div>
                        </div>
                      )}
                    </li>
                  );
                })
              )}
            </ul>
          </section>

          <section className="admin-modal-form-pane" aria-label="配对新设备">
            <div className="admin-pane-head">
              <h3>
                <KeyRound size={15} aria-hidden />
                配对新设备
              </h3>
              <p className="new-session-note">
                配对码只在这里显示一次，15 分钟内有效，使用后立即失效。
              </p>
            </div>

            {pairing && (
              <div
                ref={revealRef}
                className="pairing-reveal"
                data-testid="pairing-code"
              >
                <div className="reveal-head">
                  <strong>配对码（关闭此窗口后不再显示）</strong>
                  {pairing.expiresAt && (
                    <span title={pairing.expiresAt}>
                      有效期至 {formatAdminTime(pairing.expiresAt)}
                    </span>
                  )}
                </div>
                <code>{pairing.token}</code>
                <div className="secret-actions">
                  <button
                    type="button"
                    className="primary"
                    onClick={() => void copyText(pairing.token, "token")}
                  >
                    {copiedTarget === "token" ? (
                      <>
                        <Check size={14} aria-hidden />
                        已复制配对码
                      </>
                    ) : (
                      <>
                        <Copy size={14} aria-hidden />
                        复制配对码
                      </>
                    )}
                  </button>
                  <button type="button" onClick={clearPairing}>
                    隐藏并清除配对码
                  </button>
                </div>
                {copyError && (
                  <p className="new-session-note scope-error" role="status">
                    {copyError}
                  </p>
                )}
                <div className="pair-command-box">
                  <div className="pair-command-head">
                    <span>
                      <Terminal size={13} aria-hidden />
                      Runner 首次配对命令参考
                    </span>
                    <button
                      type="button"
                      className="admin-inline-copy"
                      onClick={() => void copyText(pairCommand, "command")}
                    >
                      {copiedTarget === "command"
                        ? "已复制模板"
                        : "复制命令模板"}
                    </button>
                  </div>
                  <pre>
                    <code>{pairCommand}</code>
                  </pre>
                  <p className="new-session-note">
                    将 <code>&lt;配对码&gt;</code> 替换为上方一次性配对码（使用{" "}
                    <code>--pair-token</code>）。请勿写入长期服务配置。
                  </p>
                </div>
              </div>
            )}

            <form
              className="new-session-form"
              onSubmit={(event) => {
                event.preventDefault();
                void createPairing();
              }}
            >
              <label>
                设备名称
                <input
                  value={name}
                  placeholder="例如：笔记本"
                  disabled={busy}
                  onChange={(event) => setName(event.target.value)}
                />
              </label>
              <RepoScopePicker
                value={scope}
                onChange={setScope}
                disabled={busy}
              />
              <button
                className="primary"
                type="submit"
                disabled={busy || cooldown.remaining > 0 || !scopeReady(scope)}
              >
                {busy ? "正在生成…" : "生成配对码"}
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
