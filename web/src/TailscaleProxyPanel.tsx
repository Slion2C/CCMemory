import { useCallback, useEffect, useState } from "react";
import { RefreshCw, ShieldCheck, Undo2 } from "lucide-react";
import { api } from "./api";

/** One detected proxy client, as returned by /api/local/tailscale-proxy. */
export type ProxyClient = {
  client: string;
  name: string;
  version: string;
  running: boolean;
  mode: string;
  status: "ready" | "manual" | "unsupported";
  reason?: string;
  manualSteps?: string[];
  present: string[];
  pending: string[];
  revision: string;
  rollbackOperationId?: string;
};

export type ProxyStatus = {
  systemProxy: {
    enabled: boolean;
    server: string;
    bypass: string[];
    owningClient?: string;
    conflict?: string;
  };
  clients: ProxyClient[];
};

export type ProxyResult = {
  state:
    | "applied"
    | "already"
    | "saved-unverified"
    | "manual"
    | "restored"
    | "conflict"
    | "failed";
  operationId?: string;
  message?: string;
  hints?: string[];
};

export const emptyProxyStatus: ProxyStatus = {
  systemProxy: { enabled: false, server: "", bypass: [] },
  clients: [],
};

export function proxyModeLabel(mode: string): string {
  switch (mode) {
    case "system-proxy":
      return "系统代理";
    case "tun":
      return "TUN";
    case "pac":
      return "PAC";
    default:
      return "未知模式";
  }
}

function proxyStateLabel(result: ProxyResult): string {
  switch (result.state) {
    case "applied":
      return "已追加绕过项";
    case "already":
      return "已包含所需条目";
    case "saved-unverified":
      return "配置已保存，浏览器路径未确认";
    case "manual":
      return "需要手动处理";
    case "restored":
      return "已撤销";
    case "conflict":
      return "配置已被修改，未撤销";
    default:
      return "操作失败";
  }
}

type Props = {
  /** The panel only exists in Local mode; App passes false for Hub origins. */
  enabled: boolean;
};

/** Adds the Tailscale bypass entry to a detected Windows proxy client. It lives
 * in the Hub launcher dialog because that is where a user sets up remote access,
 * and it works whether the Hub is running or not. */
export default function TailscaleProxyPanel({ enabled }: Props) {
  const [status, setStatus] = useState<ProxyStatus>(emptyProxyStatus);
  const [selected, setSelected] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [result, setResult] = useState<ProxyResult | undefined>(undefined);

  const load = useCallback(async () => {
    try {
      const next = await api<ProxyStatus>("/local/tailscale-proxy");
      setStatus(next);
      setError("");
      setSelected((current) => {
        if (current && next.clients.some((client) => client.client === current)) {
          return current;
        }
        return next.clients.length === 1 ? next.clients[0].client : "";
      });
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    }
  }, []);

  useEffect(() => {
    if (!enabled) return;
    void load();
  }, [enabled, load]);

  if (!enabled) return null;

  const current = status.clients.find((client) => client.client === selected);
  const canApply =
    !busy && current?.status === "ready" && current.pending.length > 0;

  const apply = async () => {
    if (!current || busy) return;
    setBusy(true);
    setResult(undefined);
    try {
      // api() serializes the body itself, so pass an object rather than a string.
      const next = await api<ProxyResult>(
        "/local/tailscale-proxy/apply",
        "POST",
        { client: current.client, revision: current.revision },
      );
      setResult(next);
      setError("");
      await load();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setBusy(false);
    }
  };

  const rollback = async () => {
    if (!current?.rollbackOperationId || busy) return;
    setBusy(true);
    setResult(undefined);
    try {
      const next = await api<ProxyResult>(
        "/local/tailscale-proxy/rollback",
        "POST",
        { client: current.client, operationId: current.rollbackOperationId },
      );
      setResult(next);
      setError("");
      await load();
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setBusy(false);
    }
  };

  return (
    <section
      className="tailscale-proxy-panel"
      aria-label="Tailscale 分流"
      data-testid="tailscale-proxy-panel"
    >
      <header className="tailscale-proxy-head">
        <div>
          <h4>Tailscale 分流</h4>
          <p>
            让本机代理放行 <code>*.ts.net</code>，代理开启时浏览器仍能打开
            MagicDNS HTTPS 入口。
          </p>
        </div>
        <button
          type="button"
          className="tailscale-proxy-refresh"
          data-testid="tailscale-proxy-refresh"
          disabled={busy}
          onClick={() => void load()}
        >
          <RefreshCw size={14} aria-hidden />
          重新检测
        </button>
      </header>

      {status.systemProxy.conflict && (
        <p className="banner error" role="alert">
          {status.systemProxy.conflict}
        </p>
      )}

      {status.clients.length === 0 ? (
        <p className="tailscale-proxy-empty" data-testid="tailscale-proxy-empty">
          未检测到受支持的代理客户端（FlClash 0.9.x 或 Clash Verge Rev）。
          请先启动代理客户端，或用其界面手动加入 <code>*.ts.net</code>。
        </p>
      ) : (
        <>
          <div
            className="tailscale-proxy-clients"
            role="radiogroup"
            aria-label="选择代理客户端"
          >
            {status.clients.map((client) => (
              <label
                key={client.client}
                className={
                  "tailscale-proxy-client" +
                  (client.client === selected ? " selected" : "")
                }
                data-testid={`tailscale-proxy-client-${client.client}`}
              >
                <input
                  type="radio"
                  name="tailscale-proxy-client"
                  value={client.client}
                  checked={client.client === selected}
                  onChange={() => {
                    setSelected(client.client);
                    setResult(undefined);
                  }}
                />
                <span className="tailscale-proxy-client-name">
                  {client.name}
                  {client.version ? (
                    <em>v{client.version}</em>
                  ) : (
                    <em>版本未知</em>
                  )}
                </span>
                <span className="tailscale-proxy-client-meta">
                  {client.running ? "运行中" : "未运行"} ·{" "}
                  {proxyModeLabel(client.mode)}
                </span>
              </label>
            ))}
          </div>

          {current && (
            <div className="tailscale-proxy-detail">
              <dl>
                <div>
                  <dt>待追加</dt>
                  <dd data-testid="tailscale-proxy-pending">
                    {current.pending.length > 0 ? current.pending.join("、") : "无"}
                  </dd>
                </div>
                <div>
                  <dt>已存在</dt>
                  <dd>
                    {current.present.length > 0 ? current.present.join("、") : "无"}
                  </dd>
                </div>
              </dl>

              {current.status !== "ready" && (
                <div
                  className="tailscale-proxy-manual"
                  data-testid="tailscale-proxy-manual"
                >
                  <p>{current.reason}</p>
                  {current.manualSteps && current.manualSteps.length > 0 && (
                    <ol>
                      {current.manualSteps.map((step) => (
                        <li key={step}>{step}</li>
                      ))}
                    </ol>
                  )}
                </div>
              )}

              <div className="tailscale-proxy-actions">
                <button
                  type="button"
                  className="primary"
                  data-testid="tailscale-proxy-apply"
                  disabled={!canApply}
                  onClick={() => void apply()}
                >
                  <ShieldCheck size={15} aria-hidden />
                  {busy ? "处理中…" : "一键配置"}
                </button>
                <button
                  type="button"
                  data-testid="tailscale-proxy-rollback"
                  disabled={busy || !current.rollbackOperationId}
                  onClick={() => void rollback()}
                >
                  <Undo2 size={14} aria-hidden />
                  撤销
                </button>
                <small>应用时该客户端可能短暂中断代理。</small>
              </div>
            </div>
          )}
        </>
      )}

      {result && (
        <p
          className={
            "banner " + (result.state === "failed" || result.state === "conflict" ? "error" : "info")
          }
          role="status"
          data-testid="tailscale-proxy-result"
        >
          {proxyStateLabel(result)}
          {result.message ? `：${result.message}` : ""}
          {result.hints && result.hints.length > 0 && (
            <span className="tailscale-proxy-hints">
              {result.hints.join(" / ")}
            </span>
          )}
        </p>
      )}

      {error && (
        <p className="banner error" role="alert" data-testid="tailscale-proxy-error">
          {error}
        </p>
      )}
    </section>
  );
}
