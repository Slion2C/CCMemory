import { useEffect, useRef, useState, type FormEvent } from "react";
import { ExternalLink, FolderOpen, Play, Square, X } from "lucide-react";
import { api } from "./api";
import { pickDirectory } from "./directoryPicker";
import { usePrivateDialog } from "./privateRequests";
import TailscaleProxyPanel from "./TailscaleProxyPanel";

export type HubLaunchState =
  "stopped" | "starting" | "running" | "stopping" | "failed";

export type HubLaunchStatus = {
  state: HubLaunchState;
  port: number;
  url: string;
  dataDir: string;
  error: string;
  defaultPort: number;
  defaultDataDir: string;
  startedAt?: string;
  /** Running Hub was not spawned by this Local process. */
  external?: boolean;
};

export const emptyHubStatus: HubLaunchStatus = {
  state: "stopped",
  port: 0,
  url: "",
  dataDir: "",
  error: "",
  defaultPort: 7434,
  defaultDataDir: "",
};

export function hubStateLabel(state: HubLaunchState): string {
  switch (state) {
    case "starting":
      return "Hub 启动中…";
    case "running":
      return "Hub 运行中";
    case "stopping":
      return "Hub 停止中…";
    case "failed":
      return "Hub 启动失败";
    default:
      return "启动 Hub";
  }
}

type Props = {
  status: HubLaunchStatus;
  onChanged: (status: HubLaunchStatus) => void;
  onClose: () => void;
};

/** Starts a local Hub child through the Local server. The browser cannot spawn
 * processes, and a Hub is a separate origin/data source; this dialog only
 * launches it and links to that origin. */
export default function HubLauncherDialog({
  status,
  onChanged,
  onClose,
}: Props) {
  const dialog = usePrivateDialog(onClose);
  const [port, setPort] = useState(() =>
    String(status.port || status.defaultPort || 7434),
  );
  const [dataDir, setDataDir] = useState(
    status.dataDir || status.defaultDataDir,
  );
  const [password, setPassword] = useState("");
  const [advanced, setAdvanced] = useState(false);
  const [picking, setPicking] = useState(false);
  const [externalConfirm, setExternalConfirm] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(status.error);
  // `defaultDataDir` arrives asynchronously from the Local status poll. Fill it
  // in only while the operator has not edited the field, so a late response can
  // never overwrite something they typed (or a directory they picked).
  const dataDirEdited = useRef(false);
  const pickAbort = useRef<AbortController | undefined>(undefined);
  useEffect(() => () => pickAbort.current?.abort(), []);
  useEffect(() => {
    const fallback = status.defaultDataDir.trim();
    if (!fallback) return;
    setDataDir((current) =>
      dataDirEdited.current || current.trim() ? current : fallback,
    );
  }, [status.defaultDataDir]);

  const chooseDirectory = async () => {
    if (picking || busy) return;
    const controller = new AbortController();
    dataDirEdited.current = true;
    pickAbort.current = controller;
    setPicking(true);
    setError("");
    try {
      const chosen = await pickDirectory(controller.signal);
      if (chosen) setDataDir(chosen);
    } catch (cause) {
      if (cause instanceof DOMException && cause.name === "AbortError") return;
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      if (pickAbort.current === controller) pickAbort.current = undefined;
      setPicking(false);
    }
  };

  const running = status.state === "running";
  const starting = busy || status.state === "starting";
  const url =
    status.url || (status.port ? `http://127.0.0.1:${status.port}` : "");

  const start = async (event: FormEvent) => {
    event.preventDefault();
    setError("");
    const portNumber = Number(port);
    if (
      !Number.isInteger(portNumber) ||
      portNumber < 1024 ||
      portNumber > 65535
    ) {
      setError("端口必须在 1024–65535 之间");
      return;
    }
    if (!dataDir.trim()) {
      setError("请填写 Hub 数据目录");
      return;
    }
    if (password.trim().length < 8) {
      setError("管理员口令至少 8 个字符");
      return;
    }
    setBusy(true);
    try {
      const next = await api<HubLaunchStatus>("/hub-launcher/start", "POST", {
        port: portNumber,
        dataDir: dataDir.trim(),
        password,
      });
      onChanged(next);
      setPassword("");
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setBusy(false);
    }
  };

  const stop = async () => {
    setBusy(true);
    setExternalConfirm(false);
    setError("");
    try {
      onChanged(await api<HubLaunchStatus>("/hub-launcher/stop", "POST", {}));
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <button
        className="new-session-backdrop"
        aria-label="关闭 hub 启动对话框"
        onClick={onClose}
      />
      <section
        className="new-session-dialog hub-launcher-dialog"
        role="dialog"
        aria-modal="true"
        aria-labelledby="hub-launcher-title"
        data-testid="hub-launcher-dialog"
        ref={dialog}
        tabIndex={-1}
      >
        <header className="new-session-head">
          <div>
            <h2 id="hub-launcher-title">启动 Hub</h2>
          </div>
          <button
            type="button"
            className="icon"
            aria-label="关闭 hub 启动对话框"
            onClick={onClose}
          >
            <X size={16} aria-hidden />
          </button>
        </header>

        {running ? (
          <div className="hub-launcher-running">
            <p className="hub-launcher-status" data-testid="hub-launcher-state">
              Hub 已在 127.0.0.1:{status.port} 运行
            </p>
            <p className="new-session-facts">
              <code data-testid="hub-launcher-url">{url}</code>
            </p>
            <p className="new-session-note">
              {status.external
                ? "此 Hub 不由当前 Local 进程启动。"
                : "口令不会保存。"}
            </p>
            <div className="new-session-actions">
              <a
                className="primary"
                href={url}
                target="_blank"
                rel="noopener noreferrer"
              >
                <ExternalLink size={15} aria-hidden />
                打开 Hub
              </a>
              <button
                type="button"
                data-testid="hub-launcher-stop"
                disabled={busy}
                onClick={() => {
                  if (status.external) {
                    setExternalConfirm(true);
                    return;
                  }
                  void stop();
                }}
              >
                <Square size={14} aria-hidden />
                {busy
                  ? "正在停止…"
                  : status.external
                    ? "关闭外部 Hub"
                    : "停止 Hub"}
              </button>
            </div>
            {status.external && externalConfirm && (
              <div
                className="hub-launcher-confirm"
                role="alertdialog"
                aria-label="确认关闭外部 Hub"
                data-testid="hub-launcher-external-confirm"
              >
                <p>
                  这将终止本机监听 {status.port} 的 AgentRepo Hub
                  进程，可能中断正在使用该 Hub 的操作。
                </p>
                <div className="new-session-actions">
                  <button
                    type="button"
                    className="primary"
                    data-testid="hub-launcher-stop-confirm"
                    disabled={busy}
                    onClick={() => void stop()}
                  >
                    确认关闭
                  </button>
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => setExternalConfirm(false)}
                  >
                    取消
                  </button>
                </div>
              </div>
            )}
            {error && (
              <p
                className="banner error"
                role="alert"
                data-testid="hub-launcher-error"
              >
                {error}
              </p>
            )}
          </div>
        ) : (
          <form
            className="new-session-form"
            onSubmit={(event) => void start(event)}
          >
            <div
              className="hub-launcher-location"
              data-testid="hub-launcher-location"
            >
              <div>
                <span>数据目录</span>
                <code>{dataDir || "未设置"}</code>
              </div>
              <div>
                <span>端口</span>
                <code>{port}</code>
              </div>
              <button
                type="button"
                data-testid="hub-launcher-change"
                onClick={() => setAdvanced((value) => !value)}
              >
                {advanced ? "收起" : "更改"}
              </button>
            </div>
            {advanced && (
              <div className="hub-launcher-grid">
                <label>
                  端口
                  <input
                    type="number"
                    min={1024}
                    max={65535}
                    data-testid="hub-launcher-port"
                    value={port}
                    onChange={(event) => setPort(event.target.value)}
                  />
                </label>
                <label>
                  数据目录（绝对路径）
                  <div className="path-input-row">
                    <input
                      data-testid="hub-launcher-dir"
                      value={dataDir}
                      onChange={(event) => {
                        dataDirEdited.current = true;
                        setDataDir(event.target.value);
                      }}
                      placeholder="例如 D:\agentrepo\hub"
                    />
                    <button
                      type="button"
                      className="path-browse"
                      data-testid="hub-launcher-browse"
                      aria-label="浏览本机目录"
                      disabled={picking || busy}
                      onClick={() => void chooseDirectory()}
                    >
                      <FolderOpen size={14} aria-hidden />
                      {picking ? "选择中…" : "浏览…"}
                    </button>
                  </div>
                </label>
              </div>
            )}
            <label>
              管理员口令（至少 8 位，不保存）
              <input
                type="password"
                autoComplete="new-password"
                data-testid="hub-launcher-password"
                value={password}
                onChange={(event) => setPassword(event.target.value)}
                placeholder="用于登录 Hub"
              />
            </label>
            {status.state === "failed" && status.error && !error && (
              <p className="banner error" role="alert">
                {status.error}
              </p>
            )}
            {error && (
              <p
                className="banner error"
                role="alert"
                data-testid="hub-launcher-error"
              >
                {error}
              </p>
            )}
            <div className="new-session-actions">
              <button type="button" onClick={onClose}>
                取消
              </button>
              <button
                className="primary"
                type="submit"
                data-testid="hub-launcher-submit"
                disabled={starting}
              >
                <Play size={15} aria-hidden />
                {starting ? "正在启动…" : "启动 Hub"}
              </button>
            </div>
          </form>
        )}
        {/* Remote access is not usable until the local proxy lets *.ts.net
            through, so the split sits here whether the Hub runs or not. */}
        <TailscaleProxyPanel enabled />
      </section>
    </>
  );
}
