import { useEffect, useId, useState } from "react";
import { api, type RepositorySummary } from "./api";
import { usePrivateRequest } from "./privateRequests";

export type RepoScope = { mode: "selected" | "all"; allowedRepos: string[]; confirmAllRepos: boolean };
export function emptyRepoScope(): RepoScope {
  return { mode: "selected", allowedRepos: [], confirmAllRepos: false };
}
export function scopeReady(value: RepoScope): boolean {
  return value.mode === "all" ? value.confirmAllRepos : value.allowedRepos.length > 0 &&
    value.allowedRepos.every((key) => key.length > 0 && key !== "*");
}
export function scopePayload(value: RepoScope) {
  return {
    allowedRepos: value.mode === "all" ? ["*"] : [...value.allowedRepos],
    confirmAllRepos: value.mode === "all" && value.confirmAllRepos,
  };
}

/** Bootstrap accepts common canonical Git keys only; no remote URLs or aliases. */
export function canonicalManualRepoKey(value: string): boolean {
  if (value.length > 512 || value !== value.trim() || value !== value.toLowerCase()) return false;
  const match = /^git:([a-z0-9](?:[a-z0-9.-]*[a-z0-9])?|\[[a-f0-9:]+\])(?::([1-9][0-9]{0,4}))?\/([a-z0-9._~-]+(?:\/[a-z0-9._~-]+)*)$/.exec(value);
  if (!match || (match[2] && Number(match[2]) > 65535)) return false;
  return !match[3].endsWith(".git") && match[3].split("/").every((part) => part !== "." && part !== "..");
}

export default function RepoScopePicker({ value, onChange, disabled = false }: {
  value: RepoScope;
  onChange: (value: RepoScope) => void;
  disabled?: boolean;
}) {
  const id = useId();
  const [repositories, setRepositories] = useState<RepositorySummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [manual, setManual] = useState("");
  const [manualError, setManualError] = useState("");
  const { begin } = usePrivateRequest();
  useEffect(() => {
    const request = begin();
    void api<{ repositories: RepositorySummary[] }>("/repos", "GET", undefined, { signal: request.signal })
      .then((result) => {
        if (!request.current()) return;
        const unique = new Map<string, RepositorySummary>();
        for (const repo of result.repositories ?? []) {
          if (typeof repo.repoKey === "string" && repo.repoKey && repo.repoKey !== "*") unique.set(repo.repoKey, repo);
        }
        setRepositories([...unique.values()]);
        setError("");
      }).catch(() => {
        if (request.current()) setError("无法读取仓库目录。可输入已确认的规范 Git 仓库标识，不会自动扩大权限。");
      }).finally(() => { if (request.current()) setLoading(false); });
  }, [begin]);
  const toggle = (key: string) => {
    onChange({ mode: "selected", confirmAllRepos: false,
      allowedRepos: value.allowedRepos.includes(key) ? value.allowedRepos.filter((item) => item !== key) : [...value.allowedRepos, key] });
  };
  const addManual = () => {
    if (!canonicalManualRepoKey(manual)) {
      setManualError("请输入小写规范标识，例如 git:github.com/team/repo；不能使用别名、URL、.git 后缀或通配符。");
      return;
    }
    if (!value.allowedRepos.includes(manual)) onChange({ mode: "selected", confirmAllRepos: false, allowedRepos: [...value.allowedRepos, manual] });
    setManual("");
    setManualError("");
  };
  const manualKeys = value.allowedRepos.filter((key) => !repositories.some((repo) => repo.repoKey === key));
  return (
    <fieldset className="repo-scope" disabled={disabled}>
      <legend>仓库授权范围</legend>
      <label className="scope-choice"><input type="radio" name={id} checked={value.mode === "selected"}
        onChange={() => { onChange(emptyRepoScope()); setManualError(""); }} />指定仓库</label>
      <label className="scope-choice"><input type="radio" name={id} checked={value.mode === "all"}
        onChange={() => { onChange({ mode: "all", allowedRepos: [], confirmAllRepos: false }); setManual(""); setManualError(""); }} />全部仓库（高权限）</label>
      {value.mode === "all" ? (
        <label className="scope-choice scope-warning"><input type="checkbox" checked={value.confirmAllRepos}
          onChange={(event) => onChange({ ...value, confirmAllRepos: event.target.checked })} />确认授予全部仓库访问权限</label>
      ) : (
        <>
          {loading && <p className="new-session-note">正在读取仓库…</p>}
          {error && <p role="status" className="new-session-note">{error}</p>}
          {!loading && repositories.length === 0 && !error && <p className="new-session-note">尚无可选仓库。可用规范标识引导首次设备接入。</p>}
          <div className="repo-scope-list">
            {repositories.map((repo) => (
              <label className="scope-choice" key={repo.repoKey}>
                <input type="checkbox" checked={value.allowedRepos.includes(repo.repoKey)} onChange={() => toggle(repo.repoKey)} />
                <span>{repo.name || repo.repoKey}<code>{repo.repoKey}</code></span>
              </label>
            ))}
            {manualKeys.map((key) => (
              <label className="scope-choice" key={key}><input type="checkbox" checked onChange={() => toggle(key)} /><span>手动标识<code>{key}</code></span></label>
            ))}
          </div>
          <label htmlFor={`${id}-manual`}>手动规范 Git 仓库标识（可选）</label>
          <div className="scope-bootstrap">
            <input id={`${id}-manual`} value={manual} maxLength={512} autoComplete="off" spellCheck={false}
              placeholder="git:github.com/team/repo" onChange={(event) => setManual(event.target.value)}
              onKeyDown={(event) => { if (event.key === "Enter") { event.preventDefault(); addManual(); } }} />
            <button type="button" onClick={addManual} disabled={!manual}>添加仓库标识</button>
          </div>
          {manualError && <p role="alert" className="new-session-note">{manualError}</p>}
          <p className="new-session-note">按服务器 repoKey 精确授权，不使用显示名称或旧别名。至少选择一个仓库。</p>
        </>
      )}
    </fieldset>
  );
}
