import { useRef, useState } from "react";
import { KeyRound, Shield } from "lucide-react";
import { ApiError, api, securityError, type AuthStatus } from "./api";
import { usePrivateRequest, useRetryCooldown } from "./privateRequests";

type Props = { onLoggedIn: (status: AuthStatus) => void };

/** Explicit credential kind: never guess password/token based on a prefix. */
export default function LoginDialog({ onLoggedIn }: Props) {
  const [kind, setKind] = useState<"password" | "token">("password");
  const [value, setValue] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const submitting = useRef(false);
  const { begin } = usePrivateRequest();
  const cooldown = useRetryCooldown();
  const submit = async () => {
    if (submitting.current || cooldown.remaining) return;
    const text = kind === "token" ? value.trim() : value;
    if (!text.trim()) { setError(kind === "password" ? "请填写管理员口令。" : "请填写访问令牌。"); return; }
    submitting.current = true;
    const request = begin();
    setBusy(true);
    setError("");
    setValue("");
    try {
      const status = await api<AuthStatus>("/auth/login", "POST", kind === "token" ? { token: text } : { password: text }, { signal: request.signal });
      if (!request.current()) return;
      if (!status.authenticated) { setError("登录失败，请检查登录方式与凭据。"); return; }
      onLoggedIn(status);
    } catch (cause) {
      if (!request.current()) return;
      cooldown.apply(cause);
      setError(cause instanceof ApiError && cause.status === 429
        ? securityError(cause, "操作过于频繁，请稍后重试。")
        : "登录失败，请检查登录方式与凭据后重试。");
    } finally {
      submitting.current = false;
      if (request.current()) setBusy(false);
    }
  };
  return (
    <div className="new-session-dialog login-dialog" role="dialog" aria-modal="true" aria-labelledby="login-title">
      <div className="login-mark" aria-hidden>
        <Shield size={22} />
      </div>
      <div className="new-session-head"><div>
        <h2 id="login-title">登录 Hub</h2>
        <p>管理员口令拥有全部管理权限。访问令牌仅拥有签发时限定的仓库范围；不根据输入前缀自动选择登录方式。</p>
      </div></div>
      <form className="new-session-form" onSubmit={(event) => { event.preventDefault(); void submit(); }}>
        <div className="login-modes">
          <button type="button" aria-label="切换到管理员口令" aria-pressed={kind === "password"} disabled={busy} onClick={() => { setKind("password"); setValue(""); setError(""); }}>
            <Shield size={15} aria-hidden /> 管理员口令
          </button>
          <button type="button" aria-label="切换到访问令牌" aria-pressed={kind === "token"} disabled={busy} onClick={() => { setKind("token"); setValue(""); setError(""); }}>
            <KeyRound size={15} aria-hidden /> 访问令牌
          </button>
        </div>
        <label className="sr-only">登录方式
          <select value={kind} disabled={busy} onChange={(event) => { setKind(event.target.value as "password" | "token"); setValue(""); setError(""); }}>
            <option value="password">管理员口令</option><option value="token">访问令牌</option>
          </select>
        </label>
        <label>{kind === "password" ? "管理员口令" : "访问令牌"}
          <input type="password" autoComplete={kind === "password" ? "current-password" : "off"} value={value}
            disabled={busy} autoFocus onChange={(event) => setValue(event.target.value)} />
        </label>
        {kind === "token" && <p className="new-session-note">请输入 art_ 开头的访问令牌。旧浏览器会话凭据不能当作访问令牌登录。</p>}
        {error && <p className="banner error" role="alert">{error}</p>}
        {cooldown.remaining > 0 && <p role="status">请等待 {cooldown.remaining} 秒后重试。</p>}
        <button className="primary" type="submit" disabled={busy || cooldown.remaining > 0}>{busy ? "正在登录…" : "登录"}</button>
      </form>
    </div>
  );
}
