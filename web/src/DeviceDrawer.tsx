import { useCallback, useRef, useState } from "react";
import { useLiveRefresh } from "./liveRefresh";
import { X } from "lucide-react";
import { api, securityError, type DeviceInfo, type PairingCode } from "./api";
import RepoScopePicker, { emptyRepoScope, scopePayload, scopeReady } from "./RepoScopePicker";
import { usePrivateDialog, usePrivateRequest, useRetryCooldown } from "./privateRequests";
import RuntimeReplacement, { type ReplacementRequest } from "./RuntimeReplacement";

type Props = { onClose: () => void };

function capabilityLine(device: DeviceInfo): string {
  const agents = device.capabilities?.agents ?? [];
  if (agents.length === 0) return "尚未上报能力";
  return agents
    .map((agent) => {
      if (!agent.available) return `${agent.name} 不可用`;
      return agent.version ? `${agent.name} ${agent.version}` : agent.name;
    })
    .join(" · ");
}

/** Admin device list: online state, capability summary, one-time pairing code, revoke. */
export default function DeviceDrawer({ onClose }: Props) {
  const [devices, setDevices] = useState<DeviceInfo[]>([]);
  const [replacements, setReplacements] = useState<ReplacementRequest[]>([]);
  const [error, setError] = useState("");
  const [name, setName] = useState("");
  const [pairing, setPairing] = useState<PairingCode>();
  const [busy, setBusy] = useState(false);
  const [scope, setScope] = useState(emptyRepoScope);
  const [revokeId, setRevokeId] = useState("");
  const mutation = usePrivateRequest();
  const metadataRequest = usePrivateRequest();
  const { begin: beginMetadata } = metadataRequest;
  const mutating = useRef(false);
  const cooldown = useRetryCooldown();
  const close = () => {
    mutation.cancel();
    metadataRequest.cancel();
    setPairing(undefined);
    onClose();
  };
  const dialog = usePrivateDialog(close);

  const load = useCallback(async (isCurrent: () => boolean = () => true) => {
    const request = beginMetadata();
    try {
      const [result, snapshot] = await Promise.all([
        api<{ devices: DeviceInfo[] }>("/hub/devices", "GET", undefined, { signal: request.signal }),
        api<{ replacements?: ReplacementRequest[] }>("/hub/protocol/snapshot", "GET", undefined, { signal: request.signal }),
      ]);
      if (!isCurrent() || !request.current()) return;
      setDevices(result.devices);
      setReplacements((snapshot.replacements ?? []).filter((item) => !item.usedAt));
      setError("");
    } catch {
      if (!isCurrent() || !request.current()) return;
      setError("无法读取设备。");
    }
  }, [beginMetadata]);

  useLiveRefresh(load, "devices");

  const createPairing = async () => {
    if (mutating.current || cooldown.remaining || !scopeReady(scope)) return;
    mutating.current = true;
    const request = mutation.begin();
    setBusy(true);
    setPairing(undefined);
    setError("");
    try {
      const result = await api<PairingCode>("/hub/devices/pairing-tokens", "POST", {
        deviceName: name.trim(), ...scopePayload(scope),
      }, { signal: request.signal });
      if (!request.current()) return;
      if (typeof result.token !== "string" || result.token.length > 512 || !/^arp_[A-Za-z0-9_-]+$/.test(result.token)) {
        setError("生成的配对码无法安全显示，请重新生成。");
        return;
      }
      setPairing(result);
      setName("");
      setScope(emptyRepoScope());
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
      await api(`/hub/devices/${encodeURIComponent(id)}/revoke`, "POST", {}, { signal: request.signal });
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
        className="new-session-dialog device-drawer"
        role="dialog"
        aria-modal="true"
        aria-labelledby="devices-title"
      >
        <div className="new-session-head">
          <div>
            <h2 id="devices-title">设备</h2>
            <p>配对码只在这里显示一次，15 分钟内有效，使用后立即失效。</p>
          </div>
          <button
            type="button"
            className="icon"
            aria-label="关闭"
            onClick={close}
          >
            <X size={18} aria-hidden />
          </button>
        </div>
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
              onChange={(event) => setName(event.target.value)}
            />
          </label>
          <RepoScopePicker value={scope} onChange={setScope} disabled={busy} />
          <button className="primary" type="submit" disabled={busy || cooldown.remaining > 0 || !scopeReady(scope)}>
            生成配对码
          </button>
        </form>
        {pairing && (
          <div className="pairing-reveal" data-testid="pairing-code">
            <p>配对码（关闭此窗口后不再显示）</p>
            <code>{pairing.token}</code>
            <button type="button" onClick={() => setPairing(undefined)}>隐藏并清除配对码</button>
            <p className="new-session-note">
              在 Runner 上使用 --pair-token。15 分钟内一次性有效。
            </p>
          </div>
        )}
        {error && (
          <p className="banner error" role="alert">
            {error}
          </p>
        )}
        {cooldown.remaining > 0 && <p role="status">请等待 {cooldown.remaining} 秒后再操作。</p>}
        {replacements.map((request) => (
          <RuntimeReplacement key={request.id} request={request} onConfirmed={() => load()} />
        ))}
        <ul className="device-list">
          {devices.length === 0 ? (
            <li className="device-empty">还没有配对的设备</li>
          ) : (
            devices.map((device) => (
              <li className="device-card" key={device.id}>
                <header>
                  <strong>{device.name || device.id}</strong>
                  <span
                    className={
                      device.online ? "device-online" : "device-offline"
                    }
                  >
                    {device.status === "revoked"
                      ? "已撤销"
                      : device.online
                        ? "在线"
                        : "离线"}
                  </span>
                </header>
                <p>
                  {[device.os, device.arch, device.hostname]
                    .filter(Boolean)
                    .join(" · ") || "环境尚未上报"}
                </p>
                <p>{capabilityLine(device)}</p>
                {device.runtimeId && <p>本次运行 {device.runtimeId}</p>}
                {device.status !== "revoked" && (revokeId === device.id ? (
                  <div className="token-revoke-confirm">
                    <p>确认撤销此设备？已有连接会断开，后续接入需重新授权。</p>
                    <button type="button" disabled={busy || cooldown.remaining > 0} onClick={() => void revoke(device.id)}>确认撤销设备</button>
                    <button type="button" disabled={busy} onClick={() => setRevokeId("")}>取消撤销</button>
                  </div>
                ) : <button type="button" disabled={busy} onClick={() => setRevokeId(device.id)}>撤销</button>))}
              </li>
            ))
          )}
        </ul>
      </div>
    </>
  );
}
