import { useEffect, useMemo, useState } from "react";
import { GitBranch, ShieldCheck } from "lucide-react";
import { api } from "./api";
import { failure } from "./hubFailure";

type InitResult = {
  requestId?: string;
  exists?: boolean;
  repoRoot?: string;
  files?: number;
  totalBytes?: number;
  excluded?: string[];
  commit?: string;
  branchResult?: string;
  error?: string;
};

function formatBytes(bytes?: number): string {
  const value = bytes ?? 0;
  if (value < 1024) return `${value} B`;
  if (value < 1024 * 1024) return `${(value / 1024).toFixed(1)} KiB`;
  if (value < 1024 * 1024 * 1024) return `${(value / (1024 * 1024)).toFixed(1)} MiB`;
  return `${(value / (1024 * 1024 * 1024)).toFixed(1)} GiB`;
}

/** Six-step guided Git initialization for one non-Git workspace.
 *
 * The design is deliberately explicit: preview before writing, never touch an
 * ancestor repository, keep .gitignore opt-in, and hand the operator the exact
 * commit and branch that the initial snapshot produced. */
export default function GitInitWizard({
  deviceId,
  deviceName,
  path,
  onClose,
  onInitialized,
}: {
  deviceId: string;
  deviceName: string;
  path: string;
  onClose: () => void;
  onInitialized?: () => void | Promise<void>;
}) {
  const [phase, setPhase] = useState<
    "loading" | "ready" | "running" | "done" | "error"
  >("loading");
  const [preview, setPreview] = useState<InitResult | null>(null);
  const [result, setResult] = useState<InitResult | null>(null);
  const [error, setError] = useState("");
  const [branch, setBranch] = useState("main");
  const [writeGitignore, setWriteGitignore] = useState(false);
  const [name, setName] = useState("");
  const [email, setEmail] = useState("");

  useEffect(() => {
    let alive = true;
    void api<InitResult>(
      `/hub/devices/${encodeURIComponent(deviceId)}/workspace/init`,
      "POST",
      { path, mode: "preview" },
    )
      .then((value) => {
        if (!alive) return;
        setPreview(value);
        setPhase("ready");
      })
      .catch((cause) => {
        if (!alive) return;
        setError(failure(cause));
        setPhase("error");
      });
    return () => {
      alive = false;
    };
  }, [deviceId, path]);

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape" && phase !== "running") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose, phase]);

  const canRun = useMemo(
    () => (preview?.files ?? 0) > 0 && branch.trim() !== "" && !preview?.exists,
    [branch, preview],
  );

  const run = async () => {
    setPhase("running");
    setError("");
    try {
      const value = await api<InitResult>(
        `/hub/devices/${encodeURIComponent(deviceId)}/workspace/init`,
        "POST",
        {
          path,
          mode: "execute",
          branch: branch.trim(),
          writeGitignore,
          name: name.trim(),
          email: email.trim(),
        },
      );
      setResult(value);
      setPhase("done");
      if (onInitialized) {
        await onInitialized();
      }
    } catch (cause) {
      setError(failure(cause));
      setPhase("error");
    }
  };

  return (
    <div
      className="recovery-backdrop"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget && phase !== "running") {
          onClose();
        }
      }}
    >
      <section
        className="recovery-dialog git-init-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="初始化 Git 仓库"
      >
        <header>
          <div>
            <strong>初始化 Git 仓库</strong>
            <p className="panel-hint">
              {deviceName} · <code>{path}</code>
            </p>
          </div>
          <button
            type="button"
            aria-label="关闭 Git 初始化"
            disabled={phase === "running"}
            onClick={onClose}
          >
            ×
          </button>
        </header>
        <div className="git-init-body">
          {phase === "loading" && <p>正在检查工作区…</p>}
          {phase === "error" && (
            <p className="banner error" role="alert">
              {error}
            </p>
          )}
          {phase === "ready" && preview?.exists && (
            <div className="git-init-result">
              <p>
                <GitBranch size={14} aria-hidden /> 这个目录已经是 Git 仓库，
                不需要重复初始化。
              </p>
              {preview.repoRoot && (
                <p>
                  仓库根目录：<code>{preview.repoRoot}</code>
                </p>
              )}
            </div>
          )}
          {phase === "ready" && preview && !preview.exists && (
            <>
              <p>
                这个工作区还不是 Git 仓库。初始化后可以使用 Git
                检查点；在此之前，目录快照会作为跨 Runner 的兜底。
              </p>
              <dl className="git-init-stats">
                <div>
                  <dt>将纳入</dt>
                  <dd>{preview.files ?? 0} 个文件</dd>
                </div>
                <div>
                  <dt>总大小</dt>
                  <dd>{formatBytes(preview.totalBytes)}</dd>
                </div>
              </dl>
              {!!preview.excluded?.length && (
                <details className="git-init-excluded">
                  <summary>
                    <ShieldCheck size={14} aria-hidden /> 不会纳入的内容（
                    {preview.excluded.length}）
                  </summary>
                  <ul>
                    {preview.excluded.map((entry) => (
                      <li key={entry}>
                        <code>{entry}</code>
                      </li>
                    ))}
                  </ul>
                </details>
              )}
              <div className="git-init-options">
                <label>
                  分支
                  <input
                    value={branch}
                    onChange={(event) => setBranch(event.target.value)}
                    disabled={phase !== "ready"}
                  />
                </label>
                <label className="git-init-check">
                  <input
                    type="checkbox"
                    checked={writeGitignore}
                    onChange={(event) => setWriteGitignore(event.target.checked)}
                  />
                  生成 .gitignore（仅在文件不存在时创建）
                </label>
                <label>
                  身份名称（可选）
                  <input
                    value={name}
                    onChange={(event) => setName(event.target.value)}
                    placeholder="留空使用全局 Git 身份或 AgentRepo 默认值"
                  />
                </label>
                <label>
                  身份邮箱（可选）
                  <input
                    value={email}
                    onChange={(event) => setEmail(event.target.value)}
                    placeholder="留空使用全局 Git 身份或 agentrepo@localhost"
                  />
                </label>
              </div>
              {(preview.files ?? 0) === 0 && (
                <p className="panel-hint">工作区为空，暂不初始化 Git。</p>
              )}
            </>
          )}
          {phase === "running" && <p role="status">正在初始化 Git 仓库…</p>}
          {phase === "done" && result && (
            <div className="git-init-result">
              <p role="status">
                Git 仓库已初始化：{result.branchResult || branch}
                {result.commit ? ` · ${result.commit.slice(0, 12)}` : ""}
              </p>
              <p className="panel-hint">
                已请求保存检查点；若没有立即完成，可在会话操作中手动保存。
              </p>
            </div>
          )}
        </div>
        <footer className="hub-ops-dialog-actions">
          {phase === "ready" && !preview?.exists && (
            <button
              type="button"
              className="primary"
              disabled={!canRun}
              onClick={() => void run()}
            >
              初始化 Git
            </button>
          )}
          <button
            type="button"
            disabled={phase === "running"}
            onClick={onClose}
          >
            关闭
          </button>
        </footer>
      </section>
    </div>
  );
}
